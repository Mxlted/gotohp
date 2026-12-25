package core

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"app/generated"

	"google.golang.org/protobuf/proto"
)

func be32(values ...uint32) []byte {
	var data []byte
	for _, value := range values {
		data = binary.BigEndian.AppendUint32(data, value)
	}
	return data
}

func testBox(kind string, parts ...[]byte) []byte {
	payload := bytes.Join(parts, nil)
	return bytes.Join([][]byte{be32(uint32(len(payload) + 8)), []byte(kind), payload}, nil)
}

func movieTime(t time.Time) uint32 {
	if t.IsZero() {
		return 0
	}
	return uint32(t.Unix() + quickTimeEpochOffset)
}

func movieHeader(started time.Time, length time.Duration) []byte {
	return testBox("mvhd", be32(0, movieTime(started), movieTime(started), 60000, uint32(length.Seconds()*60000)), make([]byte, 80))
}

func testTrack(handler, format string) []byte {
	return testBox("trak", testBox("tkhd", make([]byte, 84)), testBox("mdia",
		testBox("mdhd", make([]byte, 24)),
		testBox("hdlr", be32(0, 0), []byte(handler), make([]byte, 13)),
		testBox("minf",
			// QuickTime files describe the data reference with a second handler.
			testBox("hdlr", be32(0), []byte("dhlrurl "), make([]byte, 13)),
			testBox("stbl", testBox("stsd", be32(0, 1), testBox(format, make([]byte, 8)))))))
}

// xtraClip follows the layout of a real XTRA Muse recording: 64-bit media data
// first, then an index with camera tracks, an encoder name and an empty key list.
func xtraClip(movie []byte) (media, index []byte) {
	data := bytes.Repeat([]byte("frame"), 64)
	media = bytes.Join([][]byte{
		testBox("ftyp", []byte("isom"), be32(512), []byte("isomiso2mp41")),
		testBox("free", make([]byte, 16)),
		be32(1), []byte("mdat"), be32(0, uint32(len(data)+16)), data,
	}, nil)
	index = testBox("moov", movie,
		testTrack("vide", "hvc1"), testTrack("soun", "mp4a"), testTrack("meta", "xtmd"),
		testTrack("meta", "dbgi"), testTrack("tmcd", "tmcd"),
		testBox("udta", testBox("meta", be32(0),
			testBox("hdlr", be32(0, 0), []byte("mdirappl"), make([]byte, 9)),
			testBox("ilst",
				testBox("\xa9too", testBox("data", be32(1, 0), []byte("XTRA Xtra Muse"))),
				testBox("covr", testBox("data", be32(13, 0), make([]byte, 512)))))),
		testBox("meta", be32(0), testBox("hdlr", be32(0, 0), []byte("mdta"), make([]byte, 13)),
			testBox("keys", be32(0, 0)), testBox("ilst")))
	return media, index
}

func appleMovie(created string, movie []byte) []byte {
	return bytes.Join([][]byte{testBox("ftyp", []byte("qt  "), be32(0)), testBox("moov", movie,
		testTrack("vide", "hvc1"), testTrack("meta", "mebx"),
		testBox("meta", testBox("hdlr", be32(0, 0), []byte("mdta"), make([]byte, 13)),
			testBox("keys", be32(0, 1), testBox("mdta", []byte("com.apple.quicktime.creationdate"))),
			testBox("ilst", testBox("\x00\x00\x00\x01", testBox("data", be32(1, 0), []byte(created)))))),
	}, nil)
}

func useTimeZone(t *testing.T, offset time.Duration) {
	t.Helper()
	previous := time.Local
	time.Local = time.FixedZone("test", int(offset.Seconds()))
	t.Cleanup(func() { time.Local = previous })
}

func TestReadVideoMetadata(t *testing.T) {
	useTimeZone(t, -5*time.Hour)
	started := time.Date(2026, 1, 15, 14, 0, 0, 0, time.UTC)
	const length = 20 * time.Minute
	stopped := started.Add(length)
	xtra := VideoMetadata{RecordedAt: started, Encoder: "XTRA Xtra Muse", CameraData: []string{"xtmd", "dbgi"}}
	withDate := func(date time.Time) VideoMetadata {
		video := xtra
		video.RecordedAt = date
		return video
	}
	clip := func(movie []byte) []byte {
		media, index := xtraClip(movie)
		return append(media, index...)
	}
	wide := testBox("mvhd", []byte{1, 0, 0, 0}, be32(0, movieTime(started), 0, movieTime(started), 60000, 0, 20*60*60000), make([]byte, 80))

	for _, tc := range []struct {
		name     string
		file     string
		contents []byte
		modified time.Time
		want     VideoMetadata
	}{
		{"XTRA Muse clip", "CAM_20260115090000_0001_D.MP4", clip(movieHeader(started, length)), stopped, xtra},
		{"64-bit movie header", "clip.mp4", clip(wide), stopped, xtra},
		{"modified time lost in a copy", "clip.mp4", clip(movieHeader(started, length)), stopped.Add(72 * time.Hour), xtra},
		{"camera that stores local time", "clip.mp4", clip(movieHeader(started.Add(-5*time.Hour), length)), stopped, xtra},
		{"no recording date", "clip.mp4", clip(movieHeader(time.Time{}, length)), stopped, withDate(time.Time{})},
		{"clock counted from 1970", "clip.mp4", clip(movieHeader(started.Add(-quickTimeEpochOffset*time.Second), length)), stopped, withDate(time.Time{})},
		{"damaged entry after the header", "clip.mp4", append(testBox("ftyp", []byte("isom")), testBox("moov", movieHeader(started, length), be32(3))...), stopped, VideoMetadata{RecordedAt: started}},
		{"trimmed iPhone clip", "IMG_0421.MOV", appleMovie("2026-01-15T09:00:00-0500", movieHeader(started.Add(48*time.Hour), length)), stopped.Add(48 * time.Hour), VideoMetadata{RecordedAt: started}},
		{"unreadable iPhone date", "IMG_0421.MOV", appleMovie("yesterday", movieHeader(started, length)), stopped, VideoMetadata{RecordedAt: started}},
		{"another format named MP4", "clip.mp4", bytes.Repeat([]byte("G\x40\x11\x10"), 200), stopped, VideoMetadata{}},
		{"photo", "photo.jpg", clip(movieHeader(started, length)), stopped, VideoMetadata{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.file)
			if err := os.WriteFile(path, tc.contents, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, tc.modified, tc.modified); err != nil {
				t.Fatal(err)
			}
			got, err := ReadVideoMetadata(path)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("metadata = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

// commitTransport accepts one file and records the date and contents it received.
type commitTransport struct {
	committed time.Time
	body      []byte
}

func (c *commitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header)}
	var reply proto.Message
	switch {
	case req.Method == http.MethodPut:
		c.body = body
		reply = &generated.CommitToken{Field1: 2, Field2: []byte("receipt")}
	case strings.HasSuffix(req.URL.Path, "/uploadmedia/interactive"):
		response.Header.Set("X-GUploader-UploadID", "session")
	case req.URL.String() == photosCreateMediaItemsEndpoint:
		var commit generated.CommitUpload
		if err := proto.Unmarshal(body, &commit); err != nil {
			return nil, err
		}
		c.committed = time.Unix(commit.GetField1().GetField4().GetFileLastModifiedTimestamp(), 0).UTC()
		reply = &generated.CreateMediaItemsResponse{Item: []*generated.CreateMediaItemResponseItem{{
			ResultItem: &generated.CreateMediaItemResult{MediaKey: "key"},
		}}}
	}
	data, err := proto.Marshal(reply)
	response.Body = io.NopCloser(bytes.NewReader(data))
	return response, err
}

func TestUploadedVideoKeepsRecordingDateAndContents(t *testing.T) {
	useTimeZone(t, -5*time.Hour)
	started := time.Date(2026, 1, 15, 14, 0, 0, 0, time.UTC)
	stopped := started.Add(20 * time.Minute)
	media, index := xtraClip(movieHeader(started, 20*time.Minute))
	undatedMedia, undatedIndex := xtraClip(movieHeader(time.Time{}, 20*time.Minute))
	for _, tc := range []struct {
		name         string
		file         string
		contents     []byte
		fromFilename bool
		want         time.Time
	}{
		{"recording date", "CAM_20260115090000_0001_D.MP4", append(media, index...), false, started},
		{"filename date when chosen", "CAM_20260115080000_0001_D.MP4", append(media, index...), true, time.Date(2026, 1, 15, 13, 0, 0, 0, time.UTC)},
		{"recording date when the filename has none", "beach.mp4", append(media, index...), true, started},
		{"modified date when the video has none", "beach.mp4", append(undatedMedia, undatedIndex...), false, stopped},
		{"photos keep the modified date", "photo.jpg", []byte("pixels"), false, stopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.file)
			if err := os.WriteFile(path, tc.contents, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, stopped, stopped); err != nil {
				t.Fatal(err)
			}
			transport := &commitTransport{}
			api := duplicateTestAPI(transport.RoundTrip)
			if _, err := UploadFile(t.Context(), api, path, UploadOptions{ForceUpload: true, SetDateFromFilename: tc.fromFilename}, 0, nil); err != nil {
				t.Fatal(err)
			}
			if !transport.committed.Equal(tc.want) {
				t.Errorf("committed date = %s, want %s", transport.committed, tc.want)
			}
			if !bytes.Equal(transport.body, tc.contents) {
				t.Error("uploaded bytes differ from the local file")
			}
		})
	}
}

func TestIncompleteVideoStaysLocal(t *testing.T) {
	media, index := xtraClip(movieHeader(time.Date(2026, 1, 15, 14, 0, 0, 0, time.UTC), time.Minute))
	complete := append(bytes.Clone(media), index...)
	// Windows reserves the full size before it copies, which leaves zeros at the end.
	reserved := append(bytes.Clone(media), make([]byte, len(index))...)
	for _, tc := range []struct {
		name     string
		contents []byte
	}{
		{"cut inside the recording", complete[:len(media)-40]},
		{"cut before the index", media},
		{"cut inside the index", complete[:len(complete)-40]},
		{"reserved but not written", reserved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "CAM_20260115090000_0001_D.MP4")
			if err := os.WriteFile(path, tc.contents, 0o600); err != nil {
				t.Fatal(err)
			}
			offline := duplicateTestAPI(func(req *http.Request) (*http.Response, error) {
				t.Errorf("incomplete video reached %s", req.URL)
				return nil, http.ErrAbortHandler
			})
			item := UploadWorkItem{Kind: UploadWorkSingle, Single: &SingleMedia{Path: path}}
			result := NewUploadManager(nil, nil).processWorkItem(t.Context(), offline, item, UploadOptions{DeleteFromHost: true}, 0)
			if !result.IsError || !errors.Is(result.Error, ErrVideoIncomplete) {
				t.Fatalf("result = %+v", result)
			}
			if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, tc.contents) {
				t.Fatalf("local copy changed: %v", err)
			}

			// Turning the file filter off still sends anything as it is.
			transport := &commitTransport{}
			result = NewUploadManager(nil, nil).processWorkItem(t.Context(), duplicateTestAPI(transport.RoundTrip), item,
				UploadOptions{ForceUpload: true, DisableUnsupportedFilesFilter: true}, 0)
			if result.IsError || !bytes.Equal(transport.body, tc.contents) {
				t.Fatalf("unfiltered result = %+v", result)
			}
		})
	}
}

func TestStorageSaverWarnsAboutCameraData(t *testing.T) {
	dir := t.TempDir()
	media, index := xtraClip(movieHeader(time.Date(2026, 1, 15, 14, 0, 0, 0, time.UTC), time.Minute))
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	first := write("CAM_0001_D.MP4", append(media, index...))
	second := write("CAM_0002_D.MP4", append(media, index...))
	write("IMG_0421.MOV", appleMovie("2026-01-15T09:00:00-0500", movieHeader(time.Time{}, 0)))
	write("photo.jpg", []byte("pixels"))

	for _, saver := range []bool{false, true} {
		items, warnings, err := PlanUpload([]string{dir}, UploadOptions{Api: ApiOptions{Saver: saver}}, nil)
		if err != nil || len(items) != 4 {
			t.Fatalf("saver %t: plan = %+v, %v", saver, items, err)
		}
		if !saver {
			if len(warnings) != 0 {
				t.Fatalf("original quality produced warnings: %+v", warnings)
			}
			continue
		}
		if len(warnings) != 1 || warnings[0].Code != "storage-saver-camera-data" || !reflect.DeepEqual(warnings[0].Paths, []string{first, second}) {
			t.Fatalf("storage saver warnings = %+v", warnings)
		}
		if IsSkippedPreflightWarning(warnings[0].Code) {
			t.Fatal("the warning must not remove the videos from the upload")
		}
	}
}
