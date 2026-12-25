package core

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// MP4 and QuickTime count seconds from 1904 instead of 1970.
	quickTimeEpochOffset = 2082844800
	// The iTunes-style ©too entry, where cameras such as the XTRA Muse put their name.
	encoderItem = 0xa9746f6f
)

// ErrVideoIncomplete marks a video whose index is not in the file. Cameras write
// the index last, so an interrupted copy can keep its name and full size and
// still be unplayable.
var ErrVideoIncomplete = errors.New("this video is incomplete: its index (moov) is missing. Copy it again from the camera, then retry")

// VideoMetadata is what a camera stored about a recording in its MP4 or
// QuickTime headers.
type VideoMetadata struct {
	// RecordedAt is when recording started, or zero if the file does not say.
	RecordedAt time.Time
	// Encoder names the camera or software that wrote the file.
	Encoder string
	// CameraData lists the sensor tracks stored beside picture and sound by their
	// four-character format, such as xtmd on the XTRA Muse or gpmd on a GoPro.
	CameraData []string
}

// ReadVideoMetadata reads the headers of an MP4 or QuickTime file. Other
// formats return empty metadata.
func ReadVideoMetadata(path string) (VideoMetadata, error) {
	if !isMP4Family(path) {
		return VideoMetadata{}, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return VideoMetadata{}, fmt.Errorf("open video metadata: %w", err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return VideoMetadata{}, fmt.Errorf("stat video metadata: %w", err)
	}
	return readVideoMetadata(file, info.Size(), info.ModTime())
}

func isMP4Family(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".m4v", ".mov", ".3gp", ".3g2":
		return true
	}
	return false
}

func readVideoMetadata(reader io.ReaderAt, size int64, modified time.Time) (VideoMetadata, error) {
	movie, err := findMovieBox(reader, size)
	if err != nil || movie == nil {
		return VideoMetadata{}, err
	}

	var (
		video    VideoMetadata
		started  time.Time
		duration time.Duration
		handler  string
	)
	// Everything after the movie header only adds detail, so a malformed box ends
	// the walk without discarding what was already read.
	_ = walkMP4Boxes(reader, movie.payloadStart, movie.end, func(box mp4Box) error {
		switch string(box.typ[:]) {
		case "mvhd":
			started, duration = readMovieHeader(reader, box)
		case "meta":
			// Trimming or exporting a clip on Apple devices resets the movie header.
			// The original moment survives here, with its own UTC offset.
			value, _, err := readQuickTimeValue(reader, box, "com.apple.quicktime.creationdate")
			if err != nil {
				return nil
			}
			if t, err := time.Parse("2006-01-02T15:04:05Z0700", strings.Trim(value, "\x00 \t\r\n")); err == nil && isPlausibleRecordingTime(t) {
				video.RecordedAt = t.UTC()
			}
		case "ilst":
			if value, found, err := readQuickTimeItemValue(reader, box, encoderItem); err == nil && found {
				video.Encoder = strings.Trim(value, "\x00 \t\r\n")
			}
		case "hdlr":
			// QuickTime also has a data handler per track, which is not the media type.
			if readFourCC(reader, box, 4) != "dhlr" {
				handler = readFourCC(reader, box, 8)
			}
		case "stsd":
			// Every iPhone video carries mebx tracks, so they say nothing about the camera.
			format := readFourCC(reader, box, 12)
			if (handler == "meta" || handler == "camm") && format != "" && format != "mebx" && !slices.Contains(video.CameraData, format) {
				video.CameraData = append(video.CameraData, format)
			}
		}
		return nil
	})
	if video.RecordedAt.IsZero() && !started.IsZero() {
		video.RecordedAt = correctLocalClock(started, duration, modified)
	}
	return video, nil
}

// findMovieBox locates the index of an MP4 or QuickTime file. It returns nil
// for data in some other format.
func findMovieBox(reader io.ReaderAt, size int64) (*mp4Box, error) {
	isMP4 := false
	for offset := int64(0); offset < size; {
		box, err := readMP4Box(reader, offset, size)
		if err != nil {
			var readFailure *fs.PathError
			if errors.As(err, &readFailure) {
				return nil, err
			}
			break // The box runs past the end of the file.
		}
		switch string(box.typ[:]) {
		case "ftyp":
			isMP4 = true
		case "moov":
			return &box, nil
		}
		offset = box.end
	}
	if isMP4 {
		return nil, ErrVideoIncomplete
	}
	return nil, nil
}

func readMovieHeader(reader io.ReaderAt, box mp4Box) (time.Time, time.Duration) {
	payload, err := readBoxPayload(reader, box, 1<<10)
	if err != nil || len(payload) < 20 {
		return time.Time{}, 0
	}
	created := uint64(binary.BigEndian.Uint32(payload[4:8]))
	timescale := binary.BigEndian.Uint32(payload[12:16])
	length := uint64(binary.BigEndian.Uint32(payload[16:20]))
	if payload[0] == 1 { // 64-bit times
		if len(payload) < 32 {
			return time.Time{}, 0
		}
		created = binary.BigEndian.Uint64(payload[4:12])
		timescale = binary.BigEndian.Uint32(payload[20:24])
		length = binary.BigEndian.Uint64(payload[24:32])
	}

	started := time.Unix(int64(created)-quickTimeEpochOffset, 0).UTC()
	if !isPlausibleRecordingTime(started) {
		return time.Time{}, 0
	}
	if timescale == 0 {
		return started, 0
	}
	return started, time.Duration(float64(length) / float64(timescale) * float64(time.Second))
}

// isPlausibleRecordingTime rejects the zero dates of files without a creation
// time and of cameras whose clock was never set.
func isPlausibleRecordingTime(t time.Time) bool {
	return t.Year() >= 1990 && t.Year() <= time.Now().Year()+1
}

// correctLocalClock handles cameras that store local time where the format asks
// for UTC. A file is last written as recording stops, so a header that differs
// from that moment by exactly this computer's UTC offset holds local time.
func correctLocalClock(started time.Time, duration time.Duration, modified time.Time) time.Time {
	_, seconds := modified.In(time.Local).Zone()
	offset := time.Duration(seconds) * time.Second
	drift := started.Add(duration).Sub(modified)
	if offset != 0 && (drift-offset).Abs() <= time.Minute {
		return started.Add(-offset)
	}
	return started
}

func readFourCC(reader io.ReaderAt, box mp4Box, offset int64) string {
	var code [4]byte
	if box.payloadStart+offset+4 > box.end {
		return ""
	}
	if _, err := reader.ReadAt(code[:], box.payloadStart+offset); err != nil {
		return ""
	}
	return string(code[:])
}

// videosWithCameraData finds the single videos that carry sensor tracks.
func videosWithCameraData(items []UploadWorkItem, cancelled func() bool) []string {
	var paths []string
	for _, item := range items {
		if cancelled != nil && cancelled() {
			return nil
		}
		if item.Single == nil {
			continue
		}
		if video, err := ReadVideoMetadata(item.Single.Path); err == nil && len(video.CameraData) > 0 {
			paths = append(paths, item.Single.Path)
		}
	}
	return paths
}

// MediaDateSource names where the date sent with a file came from.
type MediaDateSource string

const (
	DateFromFilename  MediaDateSource = "filename"
	DateFromRecording MediaDateSource = "recording"
	DateFromModified  MediaDateSource = "modified"
)

// mediaDate picks the date sent with a single file. Cameras close a file when
// recording ends, so the modified time of a long clip can be many minutes late.
func (o UploadOptions) mediaDate(path string, modified time.Time, video VideoMetadata) (time.Time, MediaDateSource) {
	if o.SetDateFromFilename {
		if t, ok := parseTimestampFromFilename(path); ok {
			return t, DateFromFilename
		}
	}
	if !video.RecordedAt.IsZero() {
		return video.RecordedAt, DateFromRecording
	}
	return modified, DateFromModified
}

// VideoUpload is what a dry run reports about one video.
type VideoUpload struct {
	Date       time.Time       `json:"date"`
	DateSource MediaDateSource `json:"dateSource"`
	Encoder    string          `json:"encoder,omitempty"`
	CameraData []string        `json:"cameraData,omitempty"`
}

// DescribeVideo reports the date and camera details that go up with a video. It
// returns nil for files other than MP4 and QuickTime videos.
func DescribeVideo(path string, opts UploadOptions) (*VideoUpload, error) {
	if !isMP4Family(path) {
		return nil, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	video, err := ReadVideoMetadata(path)
	if err != nil {
		return nil, err
	}
	date, source := opts.mediaDate(path, info.ModTime(), video)
	return &VideoUpload{Date: date.UTC(), DateSource: source, Encoder: video.Encoder, CameraData: video.CameraData}, nil
}
