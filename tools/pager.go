package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

const pageReaderBufSize = 64 << 10

var pageReaderPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, pageReaderBufSize)
	},
}

// The bounded-paging limits shared by every tool that pages text into model
// context (read_artifact, read_file). Responses stay under PageMaxBytes, about
// 9,984 estimated tokens, so a page is never itself externalized to an
// artifact at the default 10,000-token inline limit; an agent whose requests
// keep a lower limit lowers the cap with WithPageBytes.
const (
	PageDefaultLines = 200
	PageMaxLines     = 500
	PageMaxBytes     = 39 << 10
	// PageScanMaxLine bounds how much of one physical line is held in memory;
	// longer lines page as byte_offset placeholders.
	PageScanMaxLine = 1 << 20
)

type pageBytesKey struct{}

// WithPageBytes caps the pages tools return under ctx at n bytes, within
// PageMaxBytes.
func WithPageBytes(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, pageBytesKey{}, n)
}

// PageBytes is the page cap under ctx: PageMaxBytes unless WithPageBytes
// lowered it.
func PageBytes(ctx context.Context) int {
	if n, ok := ctx.Value(pageBytesKey{}).(int); ok && n > 0 && n < PageMaxBytes {
		return n
	}
	return PageMaxBytes
}

// ErrPageSizeMismatch reports that the content's size did not match the size
// the caller declared, e.g. because it changed between stat and read. Callers
// wrap it with their own context.
var ErrPageSizeMismatch = errors.New("content size does not match its declared size")

// PageLines renders numbered lines from r and cannot fail on content shape:
// physical lines longer than PageScanMaxLine become bounded placeholders that
// point at their byte_offset instead of aborting the scan, and mid-line
// response-cap truncation reports the exact continuation byte_offset. noun
// names the content kind in messages (e.g. "artifact", "file").
func PageLines(ctx context.Context, r io.Reader, noun string, offset, limit int, query string) (string, error) {
	// Reserved room guarantees a truncation note always fits under the cap.
	const noteReserve = 64
	maxBytes := PageBytes(ctx)
	br := pageReaderPool.Get().(*bufio.Reader)
	br.Reset(r)
	defer func() {
		br.Reset(nil)
		pageReaderPool.Put(br)
	}()
	var out strings.Builder
	var lineBuf []byte
	var numBuf [24]byte
	lineNumber := 0
	emitted := 0
	var lineStart int64
	truncated := false
	continueAt := int64(-1)
	needle := []byte(query)
	for {
		// Lines before offset are counted, never shown, so none is held.
		keep := PageScanMaxLine
		if lineNumber+1 < offset {
			keep = 0
		}
		line, err := readPhysicalLine(ctx, br, keep, needle, lineBuf[:0])
		if err != nil {
			return "", fmt.Errorf("scan %s: %w", noun, err)
		}
		lineBuf = line.held
		if !line.readAny {
			break
		}
		lineNumber++
		start := lineStart
		lineStart += line.rawLen
		if line.sawNewline {
			lineStart++
		}
		if lineNumber < offset || (query != "" && !line.matched) {
			if !line.sawNewline {
				break
			}
			continue
		}
		overlong := int64(len(line.held)) < line.rawLen
		var entry string
		partialAllowed := false
		switch {
		case overlong && query != "":
			entry = fmt.Sprintf("%d: [query matches inside %d-byte line; read with byte_offset=%d]\n", lineNumber, line.rawLen, start)
		case overlong:
			entry = fmt.Sprintf("%d: [line is %d bytes; exceeds inline limit; read with byte_offset=%d]\n", lineNumber, line.rawLen, start)
		default:
			display := line.held
			if len(display) > 0 && display[len(display)-1] == '\r' {
				display = display[:len(display)-1]
			}
			prefixBuf := append(strconv.AppendInt(numBuf[:0], int64(lineNumber), 10), ':', ' ')
			if out.Len()+len(prefixBuf)+len(display)+1 <= maxBytes-noteReserve {
				out.Write(prefixBuf)
				out.Write(display)
				out.WriteByte('\n')
			} else {
				entry = string(prefixBuf) + string(display) + "\n"
				partialAllowed = true
			}
		}
		if entry != "" {
			if out.Len()+len(entry) > maxBytes-noteReserve {
				prefix := len(strconv.AppendInt(numBuf[:0], int64(lineNumber), 10)) + 2
				continueAt = start
				if room := maxBytes - noteReserve - out.Len(); partialAllowed && room > prefix {
					// Back a cut that splits a rune up to its boundary so the
					// character renders on the continuation page instead of as a
					// replacement on both; binary content keeps the raw cut so
					// paging still advances.
					cut := pageUTF8Boundary(entry, room)
					if room-cut >= utf8.UTFMax {
						cut = room
					}
					if cut > prefix {
						out.WriteString(entry[:cut])
						continueAt = start + int64(cut-prefix)
					}
				}
				truncated = true
				break
			}
			out.WriteString(entry)
		}
		emitted++
		if emitted >= limit {
			if line.sawNewline {
				if _, peekErr := br.Peek(1); peekErr == nil {
					truncated = true
				} else if peekErr != io.EOF {
					return "", fmt.Errorf("scan %s: %w", noun, peekErr)
				}
			}
			break
		}
		if !line.sawNewline {
			break
		}
	}
	if out.Len() == 0 {
		if query != "" {
			return CapPageText(ctx, fmt.Sprintf("No matches for %q at or after line %d.", query, offset)), nil
		}
		return fmt.Sprintf("%s has no content at or after line %d.", capitalizeNoun(noun), offset), nil
	}
	if truncated {
		if continueAt >= 0 {
			fmt.Fprintf(&out, "\n[output truncated; continue with byte_offset=%d]", continueAt)
		} else {
			fmt.Fprintf(&out, "\n[bounded %s output truncated]", noun)
		}
	}
	return CapPageText(ctx, out.String()), nil
}

type physicalLine struct {
	held       []byte
	rawLen     int64
	sawNewline bool
	matched    bool
	readAny    bool
}

// readPhysicalLine reads one newline-terminated physical line, holding at most
// keep bytes and stream-discarding the rest while counting exact byte lengths.
// The query is matched against the complete line via a carry search, so a hit
// past the held window or spanning chunk boundaries is still found.
func readPhysicalLine(ctx context.Context, br *bufio.Reader, keep int, query, heldBuf []byte) (physicalLine, error) {
	line := physicalLine{held: heldBuf}
	var carry []byte
	for {
		if err := ctx.Err(); err != nil {
			return physicalLine{}, err
		}
		chunk, readErr := br.ReadSlice('\n')
		if len(chunk) > 0 {
			line.readAny = true
			segment := chunk
			if segment[len(segment)-1] == '\n' {
				line.sawNewline = true
				segment = segment[:len(segment)-1]
			}
			line.rawLen += int64(len(segment))
			if len(line.held) < keep {
				take := min(keep-len(line.held), len(segment))
				line.held = append(line.held, segment[:take]...)
			}
			if len(query) > 0 && !line.matched && len(segment) > 0 {
				probe := segment
				if len(carry) > 0 {
					probe = append(append([]byte(nil), carry...), segment...)
				}
				line.matched = bytes.Contains(probe, query)
				if overlap := len(query) - 1; !line.matched && overlap > 0 {
					if len(probe) > overlap {
						probe = probe[len(probe)-overlap:]
					}
					carry = append(carry[:0], probe...)
				}
			}
		}
		if line.sawNewline || readErr == io.EOF {
			return line, nil
		}
		if readErr != nil && readErr != bufio.ErrBufferFull {
			return physicalLine{}, readErr
		}
	}
}

// PageByteWindow returns a raw byte window of r; paging with the reported next
// byte_offset recovers any content exactly, regardless of line structure. noun
// and name identify the content in the window header (e.g. "artifact", its ID),
// and size is the caller's authoritative content length: a shorter or longer
// stream returns ErrPageSizeMismatch.
func PageByteWindow(ctx context.Context, r io.Reader, noun, name string, size, byteOffset int64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// The window is what the cap leaves after the header and the
	// continuation note at their longest for this content, so the note is
	// never cut off however long the name.
	header := func(end int64) string {
		return fmt.Sprintf("[%s %s; bytes %d-%d of %d; raw window]\n", noun, name, byteOffset, end, size)
	}
	continues := func(end int64) string {
		return fmt.Sprintf("\n[%s continues; next byte_offset=%d]", noun, end)
	}
	window := max(int64(PageBytes(ctx)-len(header(size))-len(continues(size))), 1)
	remaining := size - byteOffset
	readLimit := min(window, remaining)
	if byteOffset > 0 {
		seeked := false
		if readLimit > 0 {
			if s, ok := r.(io.Seeker); ok {
				if _, err := s.Seek(byteOffset, io.SeekCurrent); err == nil {
					seeked = true
				}
			}
		}
		if !seeked {
			if _, err := io.CopyN(io.Discard, r, byteOffset); err != nil {
				if err == io.EOF {
					return "", ErrPageSizeMismatch
				}
				return "", err
			}
		}
	}
	buf := make([]byte, max(readLimit+1, 0))
	n, err := io.ReadFull(r, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", err
	}
	data := buf[:n]
	hasSentinel := int64(len(data)) > readLimit
	if int64(len(data)) < readLimit || (remaining > readLimit) != hasSentinel {
		return "", ErrPageSizeMismatch
	}
	data = data[:readLimit]
	end := byteOffset + int64(len(data))
	if end < size && len(data) > 0 {
		// Trim a rune split by the window edge so text pages cleanly; binary
		// content is left whole so paging always advances.
		if r, size := utf8.DecodeLastRune(data); r == utf8.RuneError && size == 1 {
			cut := len(data)
			for cut > 0 && len(data)-cut < utf8.UTFMax && (data[cut-1]&0xc0) == 0x80 {
				cut--
			}
			if cut > 0 && len(data)-cut < utf8.UTFMax && (data[cut-1]&0xc0) == 0xc0 {
				cut--
			}
			if len(data)-cut < utf8.UTFMax {
				data = data[:cut]
				end = byteOffset + int64(len(data))
			}
		}
	}
	var out strings.Builder
	out.WriteString(header(end))
	out.Write(data)
	if end < size {
		out.WriteString(continues(end))
	}
	return CapPageText(ctx, out.String()), nil
}

// CapPageText bounds a page response to the page cap under ctx (see
// PageBytes) on a rune boundary and keeps it valid UTF-8 (content may
// contain arbitrary bytes) without increasing its bounded byte size.
func CapPageText(ctx context.Context, text string) string {
	if n := PageBytes(ctx); len(text) > n {
		text = text[:pageUTF8Boundary(text, n)]
	}
	if utf8.ValidString(text) {
		return text
	}
	return string(bytes.ToValidUTF8([]byte(text), []byte("?")))
}

func pageUTF8Boundary(s string, end int) int {
	if end >= len(s) {
		return len(s)
	}
	for end > 0 && (s[end]&0xc0) == 0x80 {
		end--
	}
	return end
}

func capitalizeNoun(noun string) string {
	if noun == "" {
		return noun
	}
	return strings.ToUpper(noun[:1]) + noun[1:]
}
