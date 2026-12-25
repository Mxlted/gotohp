package core

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// A transfer fails after this long without a connection or any progress.
	uploadOutageLimit = 5 * time.Minute
	// A connection that takes no more data for this long counts as lost.
	uploadStallLimit = 2 * time.Minute
	// Asking for the state of a session needs no media, so it should answer quickly.
	uploadStatusTimeout = 30 * time.Second
)

var (
	errUploadSessionLost = errors.New("Google Photos closed the upload session")
	errUploadStalled     = errors.New("the connection stopped taking data")
)

// replyError is a reply that reached this computer but was no success. For media,
// that means anything other than a commit token.
type replyError struct {
	status int
	body   string
	stored int64 // Bytes the upload session holds, for a 308 reply.
}

func (e *replyError) Error() string {
	return fmt.Sprintf("request failed with status %d: %s", e.status, e.body)
}

// temporary reports whether the same request can still succeed. Google answers
// 308 while an upload is incomplete.
func (e *replyError) temporary() bool {
	switch e.status {
	case http.StatusPermanentRedirect, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	}
	return e.status >= 500
}

type mediaUploadAPI interface {
	GetUploadToken(ctx context.Context, sha1Hash string, fileSize int64) (string, error)
	UploadFileWithProgress(ctx context.Context, filePath string, uploadToken string, onProgress UploadProgressCallback) (ScottyFinalizeToken, error)
}

// uploadMedia sends one file and returns its commit token. If a session cannot
// continue, the file starts over in a new one.
func uploadMedia(ctx context.Context, api mediaUploadAPI, path string, hash []byte, size int64, onProgress UploadProgressCallback) (ScottyFinalizeToken, error) {
	for restarts := 0; ; restarts++ {
		session, err := api.GetUploadToken(ctx, base64.StdEncoding.EncodeToString(hash), size)
		if err != nil {
			return ScottyFinalizeToken{}, err
		}
		token, err := api.UploadFileWithProgress(ctx, path, session, func(sent, total int64, attempt int) {
			onProgress(sent, total, restarts+attempt)
		})
		if !errors.Is(err, errUploadSessionLost) || restarts == DefaultRetryConfig().MaxRetries {
			return token, err
		}
	}
}

// UploadProgressCallback is called with progress updates during file upload
// attempt is 1-based (1 = first attempt, 2 = first retry, etc.)
type UploadProgressCallback func(bytesUploaded, bytesTotal int64, attempt int)

func (a *Api) UploadFile(ctx context.Context, filePath string, uploadToken string) (ScottyFinalizeToken, error) {
	return a.UploadFileWithProgress(ctx, filePath, uploadToken, nil)
}

// UploadFileWithProgress sends a file to an upload session. After a lost
// connection it asks how much Google Photos stored and continues from there.
func (a *Api) UploadFileWithProgress(ctx context.Context, filePath string, uploadToken string, onProgress UploadProgressCallback) (ScottyFinalizeToken, error) {
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		return ScottyFinalizeToken{}, fmt.Errorf("error getting file info: %w", err)
	}
	size := fileInfo.Size()
	uploadURL := "https://photos.googleapis.com/data/upload/uploadmedia/interactive?upload_id=" + uploadToken
	if onProgress == nil {
		onProgress = func(int64, int64, int) {}
	}

	var (
		stored     int64     // Bytes that Google Photos confirmed.
		stuck      int       // Attempts in a row that stored nothing new.
		stuckSince time.Time // When the first of them failed.
	)
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return ScottyFinalizeToken{}, ctx.Err()
		}
		// Reopen the file for each attempt and stream it, so that large files never sit in memory.
		file, err := os.Open(filePath)
		if err != nil {
			return ScottyFinalizeToken{}, fmt.Errorf("error opening file: %w", err)
		}
		var sent atomic.Int64
		report := func(position int64) {
			sent.Store(position)
			onProgress(position, size, attempt)
		}
		report(stored)
		token, sendErr := a.sendFileFrom(ctx, uploadURL, file, stored, size, report)
		_ = file.Close()
		if sendErr == nil {
			return token, nil
		}
		if ctx.Err() != nil {
			return ScottyFinalizeToken{}, ctx.Err()
		}
		var reply *replyError
		if errors.As(sendErr, &reply) && !reply.temporary() {
			// A refusal to continue, unlike one of a first attempt, is no verdict on the file.
			if attempt > 1 || reply.status == http.StatusNotFound || reply.status == http.StatusGone {
				return ScottyFinalizeToken{}, fmt.Errorf("%w: %w", errUploadSessionLost, sendErr)
			}
			return ScottyFinalizeToken{}, sendErr
		}

		failedAt := time.Now()
		onProgress(sent.Load(), size, attempt+1) // Show the retry while the connection is gone.
		confirmed, finished, err := a.waitForUploadStatus(ctx, uploadURL, size, stuck)
		if err != nil {
			return ScottyFinalizeToken{}, err
		}
		if finished != nil {
			return *finished, nil
		}
		if confirmed > stored {
			stuck = 0
		} else {
			if stuck == 0 {
				stuckSince = failedAt
			}
			stuck++
			// Quick refusals are worth waiting out. Sending gigabytes for nothing is not.
			if stuck > DefaultRetryConfig().MaxRetries && time.Since(stuckSince) > uploadOutageLimit {
				return ScottyFinalizeToken{}, fmt.Errorf("upload failed after %d attempts: %w", attempt, sendErr)
			}
		}
		stored = confirmed
	}
}

// sendFileFrom sends the rest of a file, starting at offset, in one request.
func (a *Api) sendFileFrom(ctx context.Context, uploadURL string, file io.ReaderAt, offset, size int64, onProgress func(position int64)) (ScottyFinalizeToken, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stalled := time.AfterFunc(uploadStallLimit, func() { cancel(errUploadStalled) })
	defer stalled.Stop()

	progress := NewProgressReader(io.NewSectionReader(file, offset, size-offset), size, func(read, _ int64) {
		onProgress(offset + read)
	})
	req, err := a.newUploadRequest(ctx, uploadURL, &uploadBody{reader: progress, remaining: size - offset, stalled: stalled})
	if err != nil {
		return ScottyFinalizeToken{}, err
	}
	// The first request streams the whole file with chunked transfer encoding.
	req.ContentLength = -1
	if offset > 0 {
		req.ContentLength = size - offset
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, size-1, size))
	}
	token, err := a.doUploadRequest(req)
	if err != nil && errors.Is(context.Cause(ctx), errUploadStalled) {
		return ScottyFinalizeToken{}, errUploadStalled
	}
	return token, err
}

// uploadBody restarts the stall timer whenever the connection takes more data.
type uploadBody struct {
	reader    io.Reader
	remaining int64
	stalled   *time.Timer
}

func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.remaining -= int64(n)
	if err != nil || b.remaining <= 0 {
		// Nothing is left to send. Google Photos may take a while to check a large file.
		b.stalled.Stop()
	} else {
		b.stalled.Reset(uploadStallLimit)
	}
	return n, err
}

// waitForUploadStatus outlasts a lost connection and reports how many bytes the
// session holds. It returns the commit token if only the final reply was lost.
func (a *Api) waitForUploadStatus(ctx context.Context, uploadURL string, size int64, earlierTries int) (int64, *ScottyFinalizeToken, error) {
	deadline := time.Now().Add(uploadOutageLimit)
	for try := earlierTries; ; try++ {
		select {
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		case <-time.After(CalculateBackoff(min(try, 5), DefaultRetryConfig())):
		}
		// The pool can still hold the connection that just failed.
		a.client.CloseIdleConnections()
		stored, token, err := a.uploadStatus(ctx, uploadURL, size)
		if err == nil {
			return stored, token, nil
		}
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		var reply *replyError
		if errors.As(err, &reply) && !reply.temporary() {
			return 0, nil, fmt.Errorf("%w: %w", errUploadSessionLost, err)
		}
		if time.Now().After(deadline) {
			return 0, nil, fmt.Errorf("could not reach Google Photos to continue the upload: %w", err)
		}
	}
}

// uploadStatus asks a session how many bytes it has stored.
func (a *Api) uploadStatus(ctx context.Context, uploadURL string, size int64) (int64, *ScottyFinalizeToken, error) {
	ctx, cancel := context.WithTimeout(ctx, uploadStatusTimeout)
	defer cancel()
	req, err := a.newUploadRequest(ctx, uploadURL, http.NoBody)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
	token, err := a.doUploadRequest(req)
	if err == nil {
		return size, &token, nil
	}
	var reply *replyError
	// A session that holds every byte still has to finish, so keep asking.
	if errors.As(err, &reply) && reply.status == http.StatusPermanentRedirect && (reply.stored < size || size == 0) {
		return reply.stored, nil, nil
	}
	return 0, nil, err
}

func (a *Api) newUploadRequest(ctx context.Context, uploadURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, body)
	if err != nil {
		return nil, fmt.Errorf("error creating request: %w", err)
	}
	bearerToken, err := a.BearerToken()
	if err != nil {
		return nil, fmt.Errorf("failed to get bearer token: %w", err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Accept-Language", a.language)
	req.Header.Set("User-Agent", a.userAgent)
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	return req, nil
}

// doUploadRequest returns the commit token of a finished upload. Every other
// reply is a replyError.
func (a *Api) doUploadRequest(req *http.Request) (ScottyFinalizeToken, error) {
	resp, err := a.client.Do(req)
	if err != nil {
		return ScottyFinalizeToken{}, fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := ReadResponseBody(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ScottyFinalizeToken{}, &replyError{status: resp.StatusCode, body: string(body), stored: storedBytes(resp.Header.Get("Range"))}
	}
	if err != nil {
		return ScottyFinalizeToken{}, fmt.Errorf("failed to read response body: %w", err)
	}
	token, err := ParseScottyFinalizeToken(body)
	if err != nil {
		return ScottyFinalizeToken{}, &replyError{status: resp.StatusCode, body: fmt.Sprintf("invalid upload finalize response: %v", err)}
	}
	return token, nil
}

// storedBytes reads a Range header such as "bytes=0-524287". Google leaves the
// header out while a session holds nothing.
func storedBytes(header string) int64 {
	_, last, _ := strings.Cut(header, "-")
	end, err := strconv.ParseInt(last, 10, 64)
	if err != nil || end < 0 {
		return 0
	}
	return end + 1
}
