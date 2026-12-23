package main

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"hash/crc32"
	"os"
	"slices"
	"strings"
	"testing"
)

const layoutBinary = providerName + "_v1.2.3"

// layoutZIP writes members the way the release does, with the provider
// binaries executable and the documents not, at the given starting offset.
func layoutZIP(t *testing.T, prefix []byte, names ...string) []byte {
	t.Helper()
	raw := bytes.NewBuffer(slices.Clone(prefix))
	w := zip.NewWriter(raw)
	w.SetOffset(int64(len(prefix)))
	for _, name := range names {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(0o644)
		if strings.HasPrefix(name, "terraform-provider-") {
			header.SetMode(0o755)
		}
		f, err := w.CreateHeader(header)
		must(t, err)
		_, err = f.Write([]byte(name + " fixture"))
		must(t, err)
	}
	must(t, w.Close())
	return raw.Bytes()
}

func releaseLayoutZIP(t *testing.T) []byte {
	t.Helper()
	return layoutZIP(t, nil, layoutBinary, "CHANGELOG.md", "LICENSE", "README.md")
}

func zipDirectoryOffset(raw []byte) int {
	return int(binary.LittleEndian.Uint32(raw[len(raw)-6:]))
}

// executableEntry is the local header, data and descriptor of an extra
// provider binary, ready to splice into another archive.
func executableEntry(t *testing.T) []byte {
	t.Helper()
	raw := layoutZIP(t, nil, "terraform-provider-a")
	return raw[:zipDirectoryOffset(raw)]
}

// rawReadme writes the release members with README.md's data and sizes as given.
func rawReadme(t *testing.T, header *zip.FileHeader, data []byte) []byte {
	t.Helper()
	var raw bytes.Buffer
	w := zip.NewWriter(&raw)
	binaryHeader := &zip.FileHeader{Name: layoutBinary, Method: zip.Deflate}
	binaryHeader.SetMode(0o755)
	f, err := w.CreateHeader(binaryHeader)
	must(t, err)
	_, err = f.Write([]byte("provider fixture"))
	must(t, err)
	header.Name = "README.md"
	header.SetMode(0o644)
	f, err = w.CreateRaw(header)
	must(t, err)
	_, err = f.Write(data)
	must(t, err)
	must(t, w.Close())
	return raw.Bytes()
}

func verifyLayoutFixture(t *testing.T, raw []byte) error {
	t.Helper()
	dist, err := os.OpenRoot(t.TempDir())
	must(t, err)
	t.Cleanup(func() { must(t, dist.Close()) })
	const name = "fixture.zip"
	must(t, dist.WriteFile(name, raw, 0o600))
	docs := releaseDocuments{files: map[string][]byte{
		"CHANGELOG.md": []byte("CHANGELOG.md fixture"),
		"LICENSE":      []byte("LICENSE fixture"),
		"README.md":    []byte("README.md fixture"),
	}}
	return verifyArchive(dist, name, layoutBinary, "", docs)
}

func TestVerifyArchiveLayoutAcceptsTheReleaseShape(t *testing.T) {
	t.Parallel()
	if err := verifyLayoutFixture(t, releaseLayoutZIP(t)); err != nil {
		t.Fatalf("the release layout was refused: %v", err)
	}
}

type payloadReader struct {
	*bytes.Reader
	start, end int64
	read       bool
}

func (r *payloadReader) ReadAt(p []byte, off int64) (int, error) {
	if off < r.end && off+int64(len(p)) > r.start {
		r.read = true
	}
	return r.Reader.ReadAt(p, off)
}

func TestVerifyZIPLayoutRejectsGapBeforeReadingPayload(t *testing.T) {
	t.Parallel()
	raw := releaseLayoutZIP(t)
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	must(t, err)
	first := zr.File[0]
	start, err := first.DataOffset()
	must(t, err)

	// Put the gap after the last descriptor, leaving every member intact.
	offset := raw[len(raw)-6:]
	at := binary.LittleEndian.Uint32(offset)
	binary.LittleEndian.PutUint32(offset, at+1)
	raw = slices.Insert(raw, int(at), 0)
	r := &payloadReader{Reader: bytes.NewReader(raw), start: start, end: start + int64(first.CompressedSize64)}
	err = verifyZIPLayout(r, r.Size())
	if err == nil || !strings.Contains(err.Error(), "ZIP local entries do not reach the directory") {
		t.Fatalf("expected a gap before the directory, got %v", err)
	}
	if r.read {
		t.Fatal("read provider payload before rejecting the gap")
	}
}

func TestVerifyZIPLayoutRejectsOverlapBeforeReadingPayload(t *testing.T) {
	t.Parallel()
	raw := releaseLayoutZIP(t)
	// Point the second local header into the first member's compressed data.
	const dataAt = 30 + len(layoutBinary)
	second := zipDirectoryOffset(raw) + 46 + len(layoutBinary)
	binary.LittleEndian.PutUint32(raw[second+42:], uint32(dataAt))
	r := &payloadReader{Reader: bytes.NewReader(raw), start: int64(dataAt), end: int64(dataAt) + 1}
	err := verifyZIPLayout(r, r.Size())
	if r.read {
		t.Fatal("read provider payload as an overlapping local header")
	}
	if err == nil || !strings.Contains(err.Error(), "ZIP local entries are not contiguous") {
		t.Fatalf("expected an overlap, got %v", err)
	}
}

// Each fixture holds the provider binary and the three documents, which the
// member allowlist accepts, and adds bytes that archive/zip's listing skips.
// Only the layout check can refuse them.
func TestVerifyArchiveLayout(t *testing.T) {
	t.Parallel()
	le := binary.LittleEndian
	readme := []byte("readme fixture")
	hidden := []byte("hidden payload")
	for _, tc := range []struct {
		name string
		make func(*testing.T) []byte
		want string
	}{
		{"duplicate document", func(t *testing.T) []byte {
			return layoutZIP(t, nil, layoutBinary, "README.md", "README.md")
		}, `duplicate archive member "README.md"`},
		{"executable entry prepended", func(t *testing.T) []byte {
			return layoutZIP(t, executableEntry(t), layoutBinary, "CHANGELOG.md", "LICENSE", "README.md")
		}, "ZIP local entries are not contiguous at offset 0"},
		{"executable entry appended", func(t *testing.T) []byte {
			return append(releaseLayoutZIP(t), executableEntry(t)...)
		}, "invalid ZIP end record"},
		{"executable entry inserted before the directory", func(t *testing.T) []byte {
			raw := releaseLayoutZIP(t)
			entry := executableEntry(t)
			at := zipDirectoryOffset(raw)
			le.PutUint32(raw[len(raw)-6:], uint32(at+len(entry)))
			return slices.Concat(raw[:at], entry, raw[at:])
		}, "ZIP local entries do not reach the directory"},
		{"local name differs from the central name", func(t *testing.T) []byte {
			raw := releaseLayoutZIP(t)
			at := bytes.Index(raw[:zipDirectoryOffset(raw)], []byte("README.md"))
			if at < 30 || le.Uint32(raw[at-30:]) != 0x04034b50 {
				t.Fatal("README.md local header not found")
			}
			copy(raw[at:], "RUNME.exe")
			return raw
		}, `local name does not match "README.md"`},
		{"bytes after the deflate stream", func(t *testing.T) []byte {
			var compressed bytes.Buffer
			fw, err := flate.NewWriter(&compressed, flate.BestCompression)
			must(t, err)
			_, err = fw.Write(readme)
			must(t, err)
			must(t, fw.Close())
			data := append(compressed.Bytes(), hidden...)
			return rawReadme(t, &zip.FileHeader{
				Method: zip.Deflate, CRC32: crc32.ChecksumIEEE(readme),
				CompressedSize64: uint64(len(data)), UncompressedSize64: uint64(len(readme)),
			}, data)
		}, `"README.md": deflate stream ends after`},
		{"stored bytes past the declared length", func(t *testing.T) []byte {
			data := append(slices.Clone(readme), hidden...)
			return rawReadme(t, &zip.FileHeader{
				Method: zip.Store, CRC32: crc32.ChecksumIEEE(readme),
				CompressedSize64: uint64(len(data)), UncompressedSize64: uint64(len(readme)),
			}, data)
		}, `"README.md": stored sizes differ`},
		{"archive comment", func(t *testing.T) []byte {
			raw := releaseLayoutZIP(t)
			le.PutUint16(raw[len(raw)-2:], 7)
			return append(raw, "fixture"...)
		}, "invalid ZIP end record"},
		{"ZIP64 end record", func(t *testing.T) []byte {
			raw := releaseLayoutZIP(t)
			end := len(raw) - 22
			count, size, at := le.Uint16(raw[end+10:]), le.Uint32(raw[end+12:]), le.Uint32(raw[end+16:])
			record := make([]byte, 56)
			le.PutUint32(record, 0x06064b50)
			le.PutUint64(record[4:], 44)
			le.PutUint16(record[12:], 45)
			le.PutUint16(record[14:], 45)
			le.PutUint64(record[24:], uint64(count))
			le.PutUint64(record[32:], uint64(count))
			le.PutUint64(record[40:], uint64(size))
			le.PutUint64(record[48:], uint64(at))
			locator := make([]byte, 20)
			le.PutUint32(locator, 0x07064b50)
			le.PutUint64(locator[8:], uint64(end))
			le.PutUint32(locator[16:], 1)
			endRecord := slices.Clone(raw[end:])
			le.PutUint16(endRecord[8:], 0xffff)
			le.PutUint16(endRecord[10:], 0xffff)
			le.PutUint32(endRecord[12:], 0xffffffff)
			le.PutUint32(endRecord[16:], 0xffffffff)
			return slices.Concat(raw[:end], record, locator, endRecord)
		}, "invalid ZIP end record"},
		{"ZIP64 extra field", func(t *testing.T) []byte {
			return rawReadme(t, &zip.FileHeader{
				Method: zip.Store, CRC32: crc32.ChecksumIEEE(readme), Extra: []byte{1, 0, 0, 0},
				CompressedSize64: uint64(len(readme)), UncompressedSize64: uint64(len(readme)),
			}, readme)
		}, `unsupported ZIP extra field for "README.md"`},
		{"local size differs without a descriptor", func(t *testing.T) []byte {
			raw := rawReadme(t, &zip.FileHeader{
				Method: zip.Store, CRC32: crc32.ChecksumIEEE(readme),
				CompressedSize64: uint64(len(readme)), UncompressedSize64: uint64(len(readme)),
			}, readme)
			at := bytes.Index(raw[:zipDirectoryOffset(raw)], []byte("README.md"))
			raw[at-30+22]++ // The local uncompressed size.
			return raw
		}, `local CRC or sizes do not match "README.md"`},
		{"descriptor size differs", func(t *testing.T) []byte {
			raw := releaseLayoutZIP(t)
			raw[zipDirectoryOffset(raw)-4] ^= 1 // README.md's descriptor is last.
			return raw
		}, `invalid data descriptor for "README.md"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := verifyLayoutFixture(t, tc.make(t))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("verifyArchive returned %v, want an error containing %q", err, tc.want)
			}
		})
	}
}
