package xcactivitylog

import (
	"bytes"
	"encoding/json"
	"strconv"
)

const buildOperationMetricsIdentifier = "com.apple.dt.ActivityLogSectionAttachment.BuildOperationMetrics"

//nolint:gochecknoglobals // read-only
var buildOperationMetricsHeader = []byte(strconv.Itoa(len(buildOperationMetricsIdentifier)) + `"` + buildOperationMetricsIdentifier)

type buildOperationMetrics struct {
	Counters struct {
		ClangCacheHits   int `json:"clangCacheHits"`
		ClangCacheMisses int `json:"clangCacheMisses"`
		SwiftCacheHits   int `json:"swiftCacheHits"`
		SwiftCacheMisses int `json:"swiftCacheMisses"`
	} `json:"counters"`
}

type attachmentSum struct {
	hits, total, carriers, rejected int
}

// sumBuildOperationMetrics sums the cache counters of every SLF carrier shaped
// `<len>"<identifier><int>#<int>#<N>*<N-byte JSON>`, counting as rejected any
// exact header whose framing or JSON does not hold.
func sumBuildOperationMetrics(body []byte) attachmentSum {
	var s attachmentSum

	for pos := 0; ; {
		idx := bytes.Index(body[pos:], buildOperationMetricsHeader)
		if idx < 0 {
			return s
		}

		start := pos + idx
		pos = start + 1

		if start > 0 && isDigit(body[start-1]) {
			continue
		}

		var m buildOperationMetrics
		payload, ok := carrierPayload(body, start+len(buildOperationMetricsHeader))
		if !ok || json.Unmarshal(payload, &m) != nil {
			s.rejected++

			continue
		}

		s.carriers++
		c := m.Counters
		s.hits += c.ClangCacheHits + c.SwiftCacheHits
		s.total += c.ClangCacheHits + c.SwiftCacheHits + c.ClangCacheMisses + c.SwiftCacheMisses
	}
}

func carrierPayload(body []byte, pos int) ([]byte, bool) {
	_, pos, ok := readSLFInt(body, pos, '#')
	if ok {
		_, pos, ok = readSLFInt(body, pos, '#')
	}

	var n int
	if ok {
		n, pos, ok = readSLFInt(body, pos, '*')
	}

	if !ok || n > len(body)-pos {
		return nil, false
	}

	return body[pos : pos+n], true
}

func readSLFInt(body []byte, pos int, delim byte) (int, int, bool) {
	end := pos
	for end < len(body) && isDigit(body[end]) {
		end++
	}

	if end == pos || end >= len(body) || body[end] != delim {
		return 0, 0, false
	}

	n, err := strconv.Atoi(string(body[pos:end]))
	if err != nil {
		return 0, 0, false
	}

	return n, end + 1, true
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}
