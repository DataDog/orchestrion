// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package archive

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	// globalHeader is the magic string at the start of every ar archive.
	globalHeader = "!<arch>\n"
	// headerSize is the size of an ar entry header.
	headerSize = 60
	// headerTrailer ends every ar entry header.
	headerTrailer = "`\n"
)

var (
	// ErrNotArchive is returned when the input does not start with the ar
	// global header.
	ErrNotArchive = errors.New("not an ar archive")
	// ErrInvalidHeader is returned when an entry header is malformed.
	ErrInvalidHeader = errors.New("invalid ar entry header")
	// ErrWriteTooLong is returned when more data is written to an entry than
	// its header declared.
	ErrWriteTooLong = errors.New("ar: write too long")
	// ErrEntryIncomplete is returned when a new entry is started before all
	// the data declared by the previous header was written.
	ErrEntryIncomplete = errors.New("ar: previous entry is incomplete")
)

// Header describes an entry of an ar archive. Only the fields used by the Go
// toolchain's archives are kept: the modification time, owner and group are
// written as zero and ignored when reading, like the Go toolchain does.
type Header struct {
	Name string
	Mode int64
	Size int64
}

// Reader reads the entries of an ar archive, as written by the Go toolchain.
// [Reader.Next] advances to the next entry, and [Reader.Read] reads the data
// of the current entry.
type Reader struct {
	r       io.Reader
	started bool
	remain  int64 // unread bytes of the current entry
	pad     int64 // padding byte after the current entry
	buf     [headerSize]byte
}

// NewReader returns a [Reader] reading the archive from r. The global header
// is checked by the first call to [Reader.Next].
func NewReader(r io.Reader) *Reader {
	return &Reader{r: r}
}

// Next advances to the next entry and returns its header. It returns [io.EOF]
// at the end of the archive.
func (rd *Reader) Next() (*Header, error) {
	if !rd.started {
		rd.started = true
		magic := rd.buf[:len(globalHeader)]
		if _, err := io.ReadFull(rd.r, magic); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, ErrNotArchive
			}
			return nil, err
		}
		if string(magic) != globalHeader {
			return nil, ErrNotArchive
		}
	}

	if err := rd.skip(rd.remain + rd.pad); err != nil {
		return nil, err
	}
	rd.remain, rd.pad = 0, 0

	if _, err := io.ReadFull(rd.r, rd.buf[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("%w: truncated header", ErrInvalidHeader)
		}
		return nil, err
	}
	hdr, err := parseHeader(rd.buf[:])
	if err != nil {
		return nil, err
	}
	rd.remain = hdr.Size
	rd.pad = hdr.Size % 2
	return hdr, nil
}

// Read reads the data of the current entry. It returns [io.EOF] at the end of
// the entry.
func (rd *Reader) Read(b []byte) (int, error) {
	if rd.remain <= 0 {
		return 0, io.EOF
	}
	if int64(len(b)) > rd.remain {
		b = b[:rd.remain]
	}
	n, err := rd.r.Read(b)
	rd.remain -= int64(n)
	if errors.Is(err, io.EOF) && rd.remain > 0 {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (rd *Reader) skip(n int64) error {
	if n == 0 {
		return nil
	}
	if seeker, ok := rd.r.(io.Seeker); ok {
		// Seeking past the end of a file succeeds, so read the last skipped
		// byte to detect a truncated entry.
		if _, err := seeker.Seek(n-1, io.SeekCurrent); err != nil {
			return err
		}
		n = 1
	}
	if _, err := io.CopyN(io.Discard, rd.r, n); err != nil {
		if errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	return nil
}

// parseHeader decodes a 60-byte entry header: name (16 bytes), modification
// time (12), owner (6), group (6), octal mode (8), size (10) and "`\n".
func parseHeader(buf []byte) (*Header, error) {
	if string(buf[58:60]) != headerTrailer {
		return nil, fmt.Errorf("%w: bad trailer %q", ErrInvalidHeader, buf[58:60])
	}
	name := strings.TrimRight(string(buf[0:16]), " ")
	if name == "" {
		return nil, fmt.Errorf("%w: empty name", ErrInvalidHeader)
	}
	var mode int64
	if field := strings.TrimRight(string(buf[40:48]), " "); field != "" {
		var err error
		if mode, err = strconv.ParseInt(field, 8, 64); err != nil || mode < 0 {
			return nil, fmt.Errorf("%w: bad mode %q for %q", ErrInvalidHeader, field, name)
		}
	}
	field := strings.TrimRight(string(buf[48:58]), " ")
	size, err := strconv.ParseInt(field, 10, 64)
	if err != nil || size < 0 {
		return nil, fmt.Errorf("%w: bad size %q for %q", ErrInvalidHeader, field, name)
	}
	return &Header{Name: name, Mode: mode, Size: size}, nil
}

// Writer writes entries to an ar archive. A new archive must start with
// [Writer.WriteGlobalHeader]; entries can also be appended to an existing one.
type Writer struct {
	w      io.Writer
	remain int64 // bytes still to write for the current entry
	pad    bool  // whether the current entry needs a padding byte
}

// NewWriter returns a [Writer] appending entries to w.
func NewWriter(w io.Writer) *Writer {
	return &Writer{w: w}
}

// WriteGlobalHeader writes the magic string that starts an ar archive.
func (wr *Writer) WriteGlobalHeader() error {
	_, err := io.WriteString(wr.w, globalHeader)
	return err
}

// WriteHeader writes the header of a new entry. Exactly hdr.Size bytes must
// then be written with [Writer.Write].
func (wr *Writer) WriteHeader(hdr *Header) error {
	if wr.remain > 0 {
		return fmt.Errorf("%w: %d bytes missing", ErrEntryIncomplete, wr.remain)
	}
	if len(hdr.Name) == 0 || len(hdr.Name) > 16 || strings.ContainsAny(hdr.Name, " \n") {
		return fmt.Errorf("%w: invalid name %q", ErrInvalidHeader, hdr.Name)
	}
	if hdr.Size < 0 || hdr.Mode < 0 {
		return fmt.Errorf("%w: negative size or mode for %q", ErrInvalidHeader, hdr.Name)
	}
	header := fmt.Sprintf("%-16s%-12d%-6d%-6d%-8o%-10d%s", hdr.Name, 0, 0, 0, hdr.Mode, hdr.Size, headerTrailer)
	if len(header) != headerSize {
		return fmt.Errorf("%w: fields too large for %q", ErrInvalidHeader, hdr.Name)
	}
	if _, err := io.WriteString(wr.w, header); err != nil {
		return err
	}
	wr.remain = hdr.Size
	wr.pad = hdr.Size%2 == 1
	return nil
}

// Write writes data for the current entry. Writing more than the size given to
// [Writer.WriteHeader] returns [ErrWriteTooLong].
func (wr *Writer) Write(b []byte) (int, error) {
	var tooLong error
	if int64(len(b)) > wr.remain {
		b = b[:wr.remain]
		tooLong = ErrWriteTooLong
	}
	n, err := wr.w.Write(b)
	wr.remain -= int64(n)
	if err != nil {
		return n, err
	}
	if err := wr.finish(); err != nil {
		return n, err
	}
	return n, tooLong
}

// finish writes the padding byte once all data of an odd-sized entry has been
// written, so that the next entry starts at an even offset.
func (wr *Writer) finish() error {
	if wr.remain != 0 || !wr.pad {
		return nil
	}
	wr.pad = false
	_, err := wr.w.Write([]byte{'\n'})
	return err
}
