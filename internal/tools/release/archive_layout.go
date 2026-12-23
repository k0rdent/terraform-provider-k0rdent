package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"slices"
)

const (
	zipLocalHeaderSize     = 30
	zipEndSignature        = 0x06054b50
	zipCentralSignature    = 0x02014b50
	zipLocalSignature      = 0x04034b50
	zipDescriptorSignature = 0x08074b50
	zipDescriptorFlag      = 1 << 3
	zipUTF8Flag            = 1 << 11
)

type zipLocalRange struct {
	start   int64
	name    string
	extra   []byte
	central [46]byte
}

// verifyZIPLayout accounts for every byte before archive/zip is used to
// extract a member. Offsets are from the start of this file.
func verifyZIPLayout(r io.ReaderAt, size int64) error {
	dirAt, dirSize, count, err := readZIPEnd(r, size)
	if err != nil {
		return err
	}
	directory := io.NewSectionReader(r, int64(dirAt), int64(dirSize))
	localRanges := make([]zipLocalRange, 0, count)
	seen := make(map[string]struct{}, count)
	for range count {
		span, err := readZIPMember(directory, int64(dirAt))
		if err != nil {
			return err
		}
		// The release allowlist uses exact, case-sensitive names with no rewriting.
		if _, exists := seen[span.name]; exists {
			return fmt.Errorf("duplicate archive member %q", span.name)
		}
		seen[span.name] = struct{}{}
		localRanges = append(localRanges, span)
	}
	if offset, err := directory.Seek(0, io.SeekCurrent); err != nil || offset != directory.Size() {
		return errors.New("ZIP directory size does not match its entries")
	}

	return verifyZIPSpans(r, localRanges, int64(dirAt))
}

func readZIPEnd(r io.ReaderAt, size int64) (dirAt, dirSize uint32, count uint16, err error) {
	var end [22]byte // Fixed-size, single-disk ZIP end record with no comment.
	endAt := size - int64(len(end))
	if endAt < 0 {
		return 0, 0, 0, errors.New("missing ZIP end record")
	}
	if _, err := r.ReadAt(end[:], endAt); err != nil {
		return 0, 0, 0, fmt.Errorf("read ZIP end record: %w", err)
	}
	le := binary.LittleEndian
	count = le.Uint16(end[10:])
	if le.Uint32(end[:]) != zipEndSignature || le.Uint32(end[4:]) != 0 ||
		le.Uint16(end[8:]) != count || count == math.MaxUint16 || le.Uint16(end[20:]) != 0 {
		return 0, 0, 0, errors.New("invalid ZIP end record")
	}
	dirSize, dirAt = le.Uint32(end[12:]), le.Uint32(end[16:])
	if dirSize == math.MaxUint32 || dirAt == math.MaxUint32 || int64(dirAt)+int64(dirSize) != endAt {
		return 0, 0, 0, errors.New("ZIP directory does not end at the end record")
	}
	return dirAt, dirSize, count, nil
}

// Check each offset before following it: an overlapping header could point
// inside the previous member's data.
func verifyZIPSpans(r io.ReaderAt, localRanges []zipLocalRange, dirAt int64) error {
	slices.SortFunc(localRanges, func(a, b zipLocalRange) int { return cmp.Compare(a.start, b.start) })
	var next int64
	for _, span := range localRanges {
		if span.start != next {
			return fmt.Errorf("ZIP local entries are not contiguous at offset %d", next)
		}
		local := io.NewSectionReader(r, span.start, dirAt-span.start)
		length, err := readZIPLocal(local, span.central[:], []byte(span.name), span.extra)
		if err != nil {
			return err
		}
		next += length
	}
	if next != dirAt {
		return errors.New("ZIP local entries do not reach the directory")
	}

	// All local entries cover the file up to the directory. Now decode them.
	le := binary.LittleEndian
	for _, span := range localRanges {
		header := span.central[:]
		dataAt := span.start + zipLocalHeaderSize + int64(len(span.name)+len(span.extra))
		data := io.NewSectionReader(r, dataAt, int64(le.Uint32(header[20:])))
		if err := verifyZIPData(data, le.Uint16(header[10:]), le.Uint32(header[16:]), le.Uint32(header[24:])); err != nil {
			return fmt.Errorf("%q: %w", span.name, err)
		}
	}
	return nil
}

func readZIPMember(directory io.Reader, dirAt int64) (zipLocalRange, error) {
	var header [46]byte
	if _, err := io.ReadFull(directory, header[:]); err != nil {
		return zipLocalRange{}, fmt.Errorf("read ZIP central header: %w", err)
	}
	le := binary.LittleEndian
	flags, method := le.Uint16(header[8:]), le.Uint16(header[10:])
	compressed, uncompressed := le.Uint32(header[20:]), le.Uint32(header[24:])
	start := int64(le.Uint32(header[42:]))
	if le.Uint32(header[:]) != zipCentralSignature || le.Uint16(header[6:]) > 20 ||
		flags & ^uint16(zipDescriptorFlag|zipUTF8Flag) != 0 || (method != zip.Store && method != zip.Deflate) ||
		compressed == math.MaxUint32 || uncompressed == math.MaxUint32 ||
		le.Uint32(header[32:]) != 0 || start >= dirAt { // No member comment or start disk.
		return zipLocalRange{}, errors.New("invalid ZIP central header")
	}
	nameLen, extraLen := int(le.Uint16(header[28:])), int(le.Uint16(header[30:]))
	fields := make([]byte, nameLen+extraLen)
	if _, err := io.ReadFull(directory, fields); err != nil {
		return zipLocalRange{}, fmt.Errorf("read ZIP central name and extra field: %w", err)
	}
	name, extra := fields[:nameLen], fields[nameLen:]
	// The release writer's only extra field is an extended modification time.
	if unsupportedZIPExtra(extra) {
		return zipLocalRange{}, fmt.Errorf("unsupported ZIP extra field for %q", name)
	}
	return zipLocalRange{start: start, name: string(name), extra: slices.Clone(extra), central: header}, nil
}

func unsupportedZIPExtra(extra []byte) bool {
	le := binary.LittleEndian
	return len(extra) != 0 && (len(extra) != 9 || le.Uint16(extra) != 0x5455 || le.Uint16(extra[2:]) != 5 || extra[4] != 1)
}

func readZIPLocal(local *io.SectionReader, central, name, extra []byte) (int64, error) {
	var header [zipLocalHeaderSize]byte
	if _, err := io.ReadFull(local, header[:]); err != nil {
		return 0, fmt.Errorf("read local header for %q: %w", name, err)
	}
	le := binary.LittleEndian
	// Version, flags, method and DOS timestamp have the same encoding in both headers.
	if le.Uint32(header[:]) != zipLocalSignature || !bytes.Equal(header[4:14], central[6:16]) {
		return 0, fmt.Errorf("invalid local header for %q", name)
	}
	if err := readZIPLocalFields(local, header[:], name, extra); err != nil {
		return 0, err
	}

	dataStart := int64(len(header) + len(name) + len(extra))
	dataEnd := dataStart + int64(le.Uint32(central[20:]))
	if dataEnd > local.Size() {
		return 0, fmt.Errorf("ZIP data for %q runs into the directory", name)
	}
	crcAndSizes := central[16:28]
	if le.Uint16(header[6:])&zipDescriptorFlag == 0 {
		if !bytes.Equal(header[14:26], crcAndSizes) {
			return 0, fmt.Errorf("local CRC or sizes do not match %q", name)
		}
		return dataEnd, nil
	}
	// The streaming writer leaves the local CRC and sizes zero and writes a
	// signed 32-bit descriptor directly after the compressed data.
	var zeroCRCAndSizes [12]byte
	var descriptor [16]byte
	if _, err := local.ReadAt(descriptor[:], dataEnd); err != nil ||
		!bytes.Equal(header[14:26], zeroCRCAndSizes[:]) ||
		le.Uint32(descriptor[:]) != zipDescriptorSignature || !bytes.Equal(descriptor[4:], crcAndSizes) {
		return 0, fmt.Errorf("invalid data descriptor for %q", name)
	}
	return dataEnd + int64(len(descriptor)), nil
}

func readZIPLocalFields(local io.Reader, header, name, extra []byte) error {
	le := binary.LittleEndian
	if int(le.Uint16(header[26:])) != len(name) || int(le.Uint16(header[28:])) != len(extra) {
		return fmt.Errorf("local name or extra field length does not match %q", name)
	}
	fields := make([]byte, len(name)+len(extra))
	if _, err := io.ReadFull(local, fields); err != nil {
		return fmt.Errorf("read local name and extra field for %q: %w", name, err)
	}
	if !bytes.Equal(fields[:len(name)], name) {
		return fmt.Errorf("local name does not match %q", name)
	}
	if !bytes.Equal(fields[len(name):], extra) {
		return fmt.Errorf("local extra field does not match %q", name)
	}

	return nil
}

// verifyZIPData decodes a member and requires it to use every compressed
// byte, so nothing can sit after a deflate stream's end or past a stored
// member's declared length where an extractor wouldn't read it.
func verifyZIPData(data *io.SectionReader, method uint16, crc, uncompressed uint32) error {
	if uncompressed > maxProviderBinarySize {
		return fmt.Errorf("declares %d uncompressed bytes, over the %d-byte limit", uncompressed, maxProviderBinarySize)
	}
	var content io.Reader = data
	consumed := &countingByteReader{r: bufio.NewReader(data)}
	if method == zip.Deflate {
		// flate reads a byte at a time from an io.ByteReader and stops at the
		// final block, so consumed counts exactly the bytes the stream needs.
		content = flate.NewReader(consumed)
	} else if data.Size() != int64(uncompressed) {
		return errors.New("stored sizes differ")
	}
	sum := crc32.NewIEEE()
	n, err := io.Copy(sum, io.LimitReader(content, int64(uncompressed)+1))
	switch {
	case err != nil:
		return fmt.Errorf("decode: %w", err)
	case n != int64(uncompressed):
		return fmt.Errorf("decodes to %d bytes, not the declared %d", n, uncompressed)
	case sum.Sum32() != crc:
		return zip.ErrChecksum
	case method == zip.Deflate && consumed.n != data.Size():
		return fmt.Errorf("deflate stream ends after %d of %d compressed bytes", consumed.n, data.Size())
	}
	return nil
}

type countingByteReader struct {
	r *bufio.Reader
	n int64
}

func (c *countingByteReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func (c *countingByteReader) ReadByte() (byte, error) {
	b, err := c.r.ReadByte()
	if err == nil {
		c.n++
	}
	return b, err
}
