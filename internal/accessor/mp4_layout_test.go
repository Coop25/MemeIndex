package accessor

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func mp4Box(boxType string, payload int) []byte {
	b := make([]byte, 8+payload)
	binary.BigEndian.PutUint32(b, uint32(8+payload))
	copy(b[4:], boxType)
	return b
}

func mp4LargeBox(boxType string, payload int) []byte {
	b := make([]byte, 16+payload)
	binary.BigEndian.PutUint32(b, 1)
	copy(b[4:], boxType)
	binary.BigEndian.PutUint64(b[8:], uint64(16+payload))
	return b
}

func TestMP4IndexAfterMedia(t *testing.T) {
	cases := []struct {
		name    string
		file    [][]byte
		want    bool
		wantErr bool
	}{
		{name: "index first", file: [][]byte{mp4Box("ftyp", 16), mp4Box("moov", 40), mp4Box("mdat", 100)}, want: false},
		{name: "index last", file: [][]byte{mp4Box("ftyp", 16), mp4Box("free", 4), mp4Box("mdat", 100), mp4Box("moov", 40)}, want: true},
		{name: "64-bit mdat then index", file: [][]byte{mp4Box("ftyp", 16), mp4LargeBox("mdat", 100), mp4Box("moov", 40)}, want: true},
		{name: "not mp4", file: [][]byte{[]byte("ID3\x04\x00\x00\x00\x00\x00\x00 some mp3 bytes")}, want: false},
		{name: "no index", file: [][]byte{mp4Box("ftyp", 16), mp4Box("mdat", 100)}, wantErr: true},
		{name: "truncated box", file: [][]byte{mp4Box("ftyp", 16), {0, 0, 0, 4, 'm', 'd', 'a', 't'}}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Join(tc.file, nil)
			got, err := mp4IndexAfterMedia(bytes.NewReader(data), int64(len(data)))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %v", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestFaststartMP4AudioMovesIndexFirst(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	metadata := filepath.Join(dir, "chapters.txt")
	if err := os.WriteFile(metadata, []byte(";FFMETADATA1\ntitle=Faststart Test\n"+
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=20000\ntitle=One\n"+
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=20000\nEND=40000\ntitle=Two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cover := filepath.Join(dir, "cover.jpg")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=c=red:s=64x64", "-frames:v", "1", cover).CombinedOutput(); err != nil {
		t.Fatalf("make test cover: %v: %s", err, out)
	}
	src := filepath.Join(dir, "book.m4b")
	// The mp4 muxer writes the index last unless told otherwise.
	// Two audio tracks of different lengths, so dropping or mixing up either fails.
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anoisesrc=d=40:a=0.3", "-i", metadata, "-i", cover,
		"-f", "lavfi", "-i", "sine=d=25",
		"-map", "0:a", "-map", "3:a", "-map", "2:v", "-map_metadata", "1", "-map_chapters", "1", "-c:a", "aac", "-c:v", "copy",
		"-disposition:v", "attached_pic", "-f", "mp4", src).CombinedOutput(); err != nil {
		t.Fatalf("make test m4b: %v: %s", err, out)
	}
	if last, err := MP4IndexAfterMedia(src); err != nil || !last {
		t.Fatalf("test file should have its index last: %v, %v", last, err)
	}

	out := filepath.Join(dir, "book.m4b.faststart.tmp")
	if err := FaststartMP4Audio(context.Background(), src, out); err != nil {
		t.Fatalf("FaststartMP4Audio: %v", err)
	}
	if last, err := MP4IndexAfterMedia(out); err != nil || last {
		t.Fatalf("rewritten file should have its index first: %v, %v", last, err)
	}
	got, err := ProbeAudioMetadata(out)
	if err != nil {
		t.Fatalf("probe rewritten: %v", err)
	}
	if got.Title != "Faststart Test" || len(got.Chapters) != 2 {
		t.Fatalf("tags or chapters lost: title %q, %d chapters", got.Title, len(got.Chapters))
	}
	srcCounts, err := probeAudioPacketCounts(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	outCounts, err := probeAudioPacketCounts(context.Background(), out)
	if err != nil || len(outCounts) != 2 || !slices.Equal(srcCounts, outCounts) {
		t.Fatalf("audio tracks: rewritten %v, source %v (err %v)", outCounts, srcCounts, err)
	}
	if err := ExtractEmbeddedCoverArt(out, filepath.Join(dir, "extracted.jpg")); err != nil {
		t.Fatalf("embedded cover lost: %v", err)
	}
}
