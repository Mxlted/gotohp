package core

import (
	"bytes"
	"crypto/sha1"
	"os"
	"path/filepath"
	"testing"
)

func TestHashingReportsBytesRead(t *testing.T) {
	contents := bytes.Repeat([]byte("frame"), 1<<20)
	path := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	var last int64
	hash, info, err := fileSHA1WithProgress(t.Context(), path, func(bytesRead, totalBytes int64) {
		if bytesRead <= last || totalBytes != int64(len(contents)) {
			t.Errorf("progress went from %d to %d of %d", last, bytesRead, totalBytes)
		}
		last = bytesRead
	})
	if want := sha1.Sum(contents); err != nil || !bytes.Equal(hash, want[:]) || info.Size() != int64(len(contents)) {
		t.Fatalf("hash = %x, %v", hash, err)
	}
	if last == 0 {
		t.Fatal("no progress was reported")
	}
}
