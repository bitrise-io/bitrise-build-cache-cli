// Package slf tokenizes the SLF body of an .xcactivitylog; its parent internal/xcactivitylog scans that body for the hit rate, and buildanalyzer/activitylog walks these tokens.
package slf

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
)

// Kind is an SLF (Structured Log Format) token kind, per XCLogParser's lexer/Lexer.swift.
type Kind int

const (
	KindInt            Kind = iota // `N#` — integer value N
	KindString                     // `N"<N bytes>` — string of length N
	KindDouble                     // `<16 hex chars>^` — IEEE-754 LE double
	KindNil                        // `-` — nil / null
	KindClassName                  // `N%<N bytes>` — class name decl of length N
	KindClassRef                   // `N@` — ref to class pool index N (1-indexed; 0 = nil)
	KindListHeader                 // `N(` — tuple/list header, N elements follow
	KindJSONAttachment             // `N*<N bytes>` — JSON-encoded attachment payload
)

// Token is one SLF token: Int is its N (a payload's length), Str its payload, Float a double's value.
type Token struct {
	Kind  Kind
	Int   int64
	Str   string
	Float float64
}

// Reader is a pull parser over a decompressed SLF body. It owns the full
// decompressed []byte (same reason as internal/xcactivitylog — SLF payloads
// carry multi-MB rows that trip bufio.Scanner even with a bumped buffer).
type Reader struct {
	body []byte
	pos  int
}

// Magic opens every SLF body.
const Magic = "SLF0"

func NewReader(body []byte) (*Reader, error) {
	if len(body) < len(Magic) {
		return nil, errors.New("slf: body shorter than magic")
	}
	if string(body[:len(Magic)]) != Magic {
		return nil, fmt.Errorf("slf: bad magic: %q", body[:len(Magic)])
	}

	return &Reader{body: body, pos: len(Magic)}, nil
}

func (r *Reader) AtEOF() bool { return r.pos >= len(r.body) }

// Next advances past one token; an unknown sentinel is an error.
func (r *Reader) Next() (Token, error) {
	if r.AtEOF() {
		return Token{}, errEOF
	}

	// A token header is either ASCII digits ending in a sentinel, or a bare
	// `-` (nil), or 16 hex chars ending in `^` (double literal).
	start := r.pos
	for r.pos < len(r.body) {
		b := r.body[r.pos]
		switch {
		case b >= '0' && b <= '9':
			r.pos++
		case b == '-':
			if r.pos != start {
				return Token{}, fmt.Errorf("slf: digits before nil at %d", start)
			}
			r.pos++

			return Token{Kind: KindNil}, nil
		case b >= 'a' && b <= 'f':
			return r.readDouble(start)
		default:
			return r.readSentinel(start, b)
		}
	}

	return Token{}, fmt.Errorf("slf: truncated token at %d", start)
}

func (r *Reader) readDouble(start int) (Token, error) {
	for r.pos < len(r.body) {
		b := r.body[r.pos]
		if b == '^' {
			hexStr := string(r.body[start:r.pos])
			r.pos++

			return decodeDouble(hexStr, start)
		}
		if !isHex(b) {
			return Token{}, fmt.Errorf("slf: bad double hex at %d: %q", start, b)
		}
		r.pos++
	}

	return Token{}, fmt.Errorf("slf: unterminated double literal from %d", start)
}

func decodeDouble(hexStr string, start int) (Token, error) {
	if len(hexStr) != 16 {
		return Token{}, fmt.Errorf("slf: double literal wrong length at %d: %q", start, hexStr)
	}

	raw, err := hex.DecodeString(hexStr)
	if err != nil {
		return Token{}, fmt.Errorf("slf: double hex decode at %d: %w", start, err)
	}

	bits := binary.LittleEndian.Uint64(raw)

	return Token{Kind: KindDouble, Float: math.Float64frombits(bits)}, nil
}

func (r *Reader) readSentinel(start int, sentinel byte) (Token, error) {
	numStr := string(r.body[start:r.pos])
	var n int64
	if numStr != "" {
		// Xcode writes max uint64 for unset optional ints, so parse unsigned.
		u, err := strconv.ParseUint(numStr, 10, 64)
		if err != nil {
			return Token{}, fmt.Errorf("slf: bad digits at %d: %w", start, err)
		}

		n = int64(u) //nolint:gosec // intentional wrap: ints are opaque flags at this layer
	}

	r.pos++

	switch sentinel {
	case '#':
		return Token{Kind: KindInt, Int: n}, nil
	case '@':
		return Token{Kind: KindClassRef, Int: n}, nil
	case '(':
		return Token{Kind: KindListHeader, Int: n}, nil
	case '"':
		return r.consumePayload(KindString, n)
	case '%':
		return r.consumePayload(KindClassName, n)
	case '*':
		return r.consumePayload(KindJSONAttachment, n)
	case '^':
		return decodeDouble(numStr, start)
	default:
		return Token{}, fmt.Errorf("slf: unknown sentinel %q at %d (numeric %q)", sentinel, start, numStr)
	}
}

func (r *Reader) consumePayload(kind Kind, n int64) (Token, error) {
	if n < 0 || n > int64(len(r.body)-r.pos) {
		return Token{}, fmt.Errorf("slf: payload length %d out of bounds at %d", n, r.pos)
	}

	val := string(r.body[r.pos : r.pos+int(n)])
	r.pos += int(n)

	return Token{Kind: kind, Int: n, Str: val}, nil
}

var errEOF = errors.New("slf: EOF")

func isHex(b byte) bool {
	switch {
	case b >= '0' && b <= '9':
		return true
	case b >= 'a' && b <= 'f':
		return true
	default:
		return false
	}
}
