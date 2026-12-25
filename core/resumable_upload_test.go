package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

var (
	testReceipt    = []byte("\x08\x02\x12\x07receipt") // Commit token with version 2 and an opaque value.
	errTestNetwork = errors.New("connection reset by peer")
)

// sessionServer imitates Google's upload sessions, which keep the bytes they
// received when a connection drops.
type sessionServer struct {
	contents []byte
	started  time.Time
	stored   []byte
	sessions int
	queries  int
	sends    []int // The offset at which each media request started.

	arrive       []int                    // Bytes that reach the session before each media request fails.
	forgets      bool                     // Failed requests store nothing.
	stalls       bool                     // Failed requests hang instead of returning an error.
	slow         time.Duration            // How long each media request takes.
	losesReply   bool                     // The reply to the last byte never arrives.
	finishing    int                      // Status requests answered before a complete upload is ready.
	sessionReply []int                    // Statuses that refuse the first requests for a session.
	statusReply  int                      // Status that refuses every question about a session.
	mediaReply   map[int]int              // Status that refuses a media request, by its number.
	offline      func(time.Duration) bool // Whether the network is down after some time.
}

func (s *sessionServer) RoundTrip(req *http.Request) (*http.Response, error) {
	if s.offline != nil && s.offline(time.Since(s.started)) {
		return nil, errTestNetwork
	}
	reply := func(status int, body []byte, header ...string) (*http.Response, error) {
		response := &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}
		if len(header) == 2 {
			response.Header.Set(header[0], header[1])
		}
		return response, nil
	}
	if req.Method == http.MethodPost {
		if len(s.sessionReply) > 0 {
			status := s.sessionReply[0]
			s.sessionReply = s.sessionReply[1:]
			return reply(status, nil)
		}
		s.sessions++
		s.stored = nil
		return reply(http.StatusOK, nil, "X-GUploader-UploadID", fmt.Sprint("session-", s.sessions))
	}
	if got, want := req.URL.Query().Get("upload_id"), fmt.Sprint("session-", s.sessions); got != want {
		return nil, fmt.Errorf("request for %s while %s is open", got, want)
	}

	contentRange := req.Header.Get("Content-Range")
	if contentRange == fmt.Sprintf("bytes */%d", len(s.contents)) {
		s.queries++
		switch {
		case s.statusReply != 0:
			return reply(s.statusReply, nil)
		case len(s.stored) == len(s.contents) && s.finishing == 0:
			return reply(http.StatusOK, testReceipt)
		case len(s.stored) == 0:
			return reply(http.StatusPermanentRedirect, nil)
		}
		s.finishing = max(0, s.finishing-1)
		return reply(http.StatusPermanentRedirect, nil, "Range", fmt.Sprintf("bytes=0-%d", len(s.stored)-1))
	}

	offset := 0
	if contentRange != "" {
		if _, err := fmt.Sscanf(contentRange, fmt.Sprintf("bytes %%d-%d/%d", len(s.contents)-1, len(s.contents)), &offset); err != nil {
			return nil, fmt.Errorf("content range %q: %w", contentRange, err)
		}
		if req.ContentLength != int64(len(s.contents)-offset) {
			return nil, fmt.Errorf("content length = %d for %s", req.ContentLength, contentRange)
		}
	}
	number := len(s.sends)
	s.sends = append(s.sends, offset)
	time.Sleep(s.slow)
	if status := s.mediaReply[number]; status != 0 {
		return reply(status, nil)
	}
	if offset != len(s.stored) {
		return nil, fmt.Errorf("media starts at %d after %d stored bytes", offset, len(s.stored))
	}
	if number < len(s.arrive) {
		data := make([]byte, s.arrive[number])
		if _, err := io.ReadFull(req.Body, data); err != nil {
			return nil, err
		}
		if !s.forgets {
			s.stored = append(s.stored, data...)
		}
		if s.stalls {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		return nil, errTestNetwork
	}
	data, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	s.stored = append(s.stored, data...)
	if s.losesReply {
		return nil, errTestNetwork
	}
	return reply(http.StatusOK, testReceipt)
}

func TestUploadContinuesAfterInterruptions(t *testing.T) {
	contents := bytes.Repeat([]byte("0123456789abcdef"), 1000)
	until := func(limit time.Duration) func(time.Duration) bool {
		return func(elapsed time.Duration) bool { return elapsed > 0 && elapsed < limit }
	}
	for _, tc := range []struct {
		name     string
		server   sessionServer
		sends    []int // Offsets, unless the number of attempts depends on jitter.
		sessions int
		wantErr  string
		minTime  time.Duration
		maxTime  time.Duration
	}{
		{name: "no interruption", sends: []int{0}, sessions: 1},
		{name: "two dropped connections", server: sessionServer{arrive: []int{3000, 2000}}, sends: []int{0, 3000, 5000}, sessions: 1, maxTime: 5 * time.Second},
		{name: "many drops that each make progress", server: sessionServer{arrive: []int{100, 100, 100, 100, 100, 100}}, sends: []int{0, 100, 200, 300, 400, 500, 600}, sessions: 1},
		{name: "only the reply is lost", server: sessionServer{losesReply: true}, sends: []int{0}, sessions: 1},
		{name: "reply lost while the session is finishing", server: sessionServer{losesReply: true, finishing: 3}, sends: []int{0}, sessions: 1},
		{name: "four minutes offline", server: sessionServer{arrive: []int{3000}, offline: until(4 * time.Minute)}, sends: []int{0, 3000}, sessions: 1, minTime: 4 * time.Minute, maxTime: 5 * time.Minute},
		{name: "offline for too long", server: sessionServer{arrive: []int{3000}, offline: until(time.Hour)}, sends: []int{0}, sessions: 1, wantErr: "could not reach Google Photos", minTime: 5 * time.Minute, maxTime: 6 * time.Minute},
		{name: "connection that stops taking data", server: sessionServer{arrive: []int{3000}, stalls: true}, sends: []int{0, 3000}, sessions: 1, minTime: 2 * time.Minute, maxTime: 3 * time.Minute},
		{name: "server kept nothing", server: sessionServer{arrive: []int{3000}, forgets: true}, sends: []int{0, 0}, sessions: 1},
		{name: "server never keeps a slow upload", server: sessionServer{arrive: make([]int, 50), slow: 10 * time.Minute}, sends: []int{0, 0, 0, 0}, sessions: 1, wantErr: "upload failed after 4 attempts"},
		{name: "server refuses data for a while", server: sessionServer{arrive: []int{3000}, mediaReply: map[int]int{1: 503, 2: 503, 3: 503, 4: 503, 5: 503, 6: 429, 7: 503}}, sends: []int{0, 3000, 3000, 3000, 3000, 3000, 3000, 3000, 3000}, sessions: 1, minTime: 90 * time.Second, maxTime: 2 * time.Minute},
		{name: "server refuses data for too long", server: sessionServer{arrive: make([]int, 50)}, sessions: 1, wantErr: "attempts: request failed: ", minTime: 5 * time.Minute, maxTime: 7 * time.Minute},
		{name: "session expired", server: sessionServer{arrive: []int{3000}, statusReply: http.StatusNotFound}, sends: []int{0, 0}, sessions: 2},
		{name: "status requests not supported", server: sessionServer{arrive: []int{3000}, statusReply: http.StatusBadRequest}, sends: []int{0, 0}, sessions: 2},
		{name: "rest of the file refused", server: sessionServer{arrive: []int{3000}, mediaReply: map[int]int{1: http.StatusBadRequest}}, sends: []int{0, 3000, 0}, sessions: 2},
		{name: "server error", server: sessionServer{mediaReply: map[int]int{0: http.StatusServiceUnavailable}}, sends: []int{0, 0}, sessions: 1},
		{name: "file refused", server: sessionServer{mediaReply: map[int]int{0: http.StatusRequestEntityTooLarge}}, sends: []int{0}, sessions: 1, wantErr: "status 413", maxTime: time.Second},
		{name: "session opens on the third try", server: sessionServer{sessionReply: []int{503, 429}}, sends: []int{0}, sessions: 1},
		{name: "session refused", server: sessionServer{sessionReply: []int{403, 403}}, sends: []int{}, wantErr: "status 403", maxTime: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "clip.mp4")
			if err := os.WriteFile(path, contents, 0o600); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				server := tc.server
				server.contents, server.started = contents, time.Now()
				api := duplicateTestAPI(server.RoundTrip)
				var positions []int64
				var lastAttempt int
				token, err := uploadMedia(t.Context(), api, path, []byte("hash"), int64(len(contents)), func(sent, total int64, attempt int) {
					if total != int64(len(contents)) || sent < 0 || sent > total || attempt < lastAttempt {
						t.Errorf("progress %d of %d on attempt %d after attempt %d", sent, total, attempt, lastAttempt)
					}
					if attempt > lastAttempt || len(positions) == 0 {
						positions = append(positions, sent)
					}
					lastAttempt = attempt
				})
				elapsed := time.Since(server.started)
				if (tc.sends != nil && !slices.Equal(server.sends, tc.sends)) || server.sessions != tc.sessions {
					t.Errorf("media requests started at %v in %d sessions, want %v in %d", server.sends, server.sessions, tc.sends, tc.sessions)
				}
				if elapsed < tc.minTime || (tc.maxTime > 0 && elapsed > tc.maxTime) {
					t.Errorf("took %s, want %s to %s", elapsed, tc.minTime, tc.maxTime)
				}
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("error = %v, want %q", err, tc.wantErr)
					}
					return
				}
				if err != nil || !bytes.Equal(token.Raw, testReceipt) {
					t.Fatalf("token = %q, %v", token.Raw, err)
				}
				if !bytes.Equal(server.stored, contents) {
					t.Fatalf("server holds %d bytes that differ from the %d-byte file", len(server.stored), len(contents))
				}
			})
		})
	}
}

func TestCancelEndsTheWaitForAConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(path, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		server := &sessionServer{contents: make([]byte, 1000), started: start, arrive: []int{500}, offline: func(elapsed time.Duration) bool { return elapsed > 0 }}
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(90*time.Second, cancel)
		_, err := uploadMedia(ctx, duplicateTestAPI(server.RoundTrip), path, []byte("hash"), 1000, func(int64, int64, int) {})
		if !errors.Is(err, context.Canceled) || time.Since(start) != 90*time.Second {
			t.Fatalf("error = %v after %s", err, time.Since(start))
		}
	})
}

// The waits for a lost connection must not apply to an account that Google refuses.
func TestRefusedAccountEndsAnUpload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(path, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		start, refusals := time.Now(), 0
		server := &sessionServer{contents: make([]byte, 1000), started: start, arrive: []int{500}, slow: time.Hour}
		api := duplicateTestAPI(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "android.googleapis.com" {
				return server.RoundTrip(req)
			}
			refusals++
			return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader("Error=BadAuthentication"))}, nil
		})
		api.authResponseCache = map[string]string{"Auth": "token", "Expiry": fmt.Sprint(start.Add(30 * time.Minute).Unix())}
		_, err := uploadMedia(t.Context(), api, path, []byte("hash"), 1000, func(int64, int64, int) {})
		if err == nil || !strings.Contains(err.Error(), "BadAuthentication") {
			t.Fatalf("error = %v", err)
		}
		if waited := time.Since(start) - time.Hour; refusals != 2 || waited > 5*time.Second {
			t.Fatalf("gave up %s after the connection dropped, with %d token requests", waited, refusals)
		}
	})
}

// The fake above skips net/http, which treats 308 as a redirect and handles
// broken request bodies differently for each protocol version.
func TestUploadContinuesOverRealConnections(t *testing.T) {
	contents := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	path := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, http2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("HTTP2=%t", http2), func(t *testing.T) {
			t.Parallel()
			const kept = 300_000
			var received bytes.Buffer
			var requests []string
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				contentRange := r.Header.Get("Content-Range")
				requests = append(requests, fmt.Sprintf("%s %d %s", r.Proto, r.ContentLength, contentRange))
				switch {
				case r.Method == http.MethodPost:
					w.Header().Set("X-GUploader-UploadID", "session")
				case strings.HasPrefix(contentRange, "bytes */"):
					w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", received.Len()-1))
					w.WriteHeader(http.StatusPermanentRedirect)
				case received.Len() == 0:
					_, _ = io.CopyN(&received, r.Body, kept)
					panic(http.ErrAbortHandler)
				default:
					_, _ = io.Copy(&received, r.Body)
					_, _ = w.Write(testReceipt)
				}
			}))
			server.EnableHTTP2 = http2
			server.StartTLS()
			defer server.Close()

			transport := server.Client().Transport.(*http.Transport).Clone()
			transport.TLSClientConfig.ServerName = "example.com"
			transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			api := duplicateTestAPI(nil)
			api.client = &http.Client{Transport: transport}
			token, err := uploadMedia(t.Context(), api, path, []byte("hash"), int64(len(contents)), func(int64, int64, int) {})
			if err != nil || !bytes.Equal(token.Raw, testReceipt) {
				t.Fatalf("token = %q, %v; requests %q", token.Raw, err, requests)
			}
			proto := "HTTP/1.1"
			if http2 {
				proto = "HTTP/2.0"
			}
			want := []string{ // After the request that opens the session.
				proto + " -1 ",
				fmt.Sprintf("%s 0 bytes */%d", proto, len(contents)),
				fmt.Sprintf("%s %d bytes %d-%d/%d", proto, len(contents)-kept, kept, len(contents)-1, len(contents)),
			}
			if len(requests) != 4 || !slices.Equal(requests[1:], want) {
				t.Errorf("requests = %q, want %q after the first", requests, want)
			}
			if !bytes.Equal(received.Bytes(), contents) {
				t.Error("received bytes differ from the file")
			}
		})
	}
}
