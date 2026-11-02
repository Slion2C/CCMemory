package transcript

import (
	"bytes"
	"io"
	"os"
)

const (
	// inspectWindow bounds how much of a transcript is read while building the
	// catalog entry. Identity and the first genuine prompt live at the start.
	InspectWindow = 256 << 10
	// maxLine bounds a single JSONL record read from a native index file.
	MaxLine = 16 << 20
)

// readLines reads at most inspectWindow bytes from the start of a transcript
// and returns its JSONL lines plus how many of them were newline-terminated.
//
// A torn trailing record (the file continues past what was read) is dropped
// instead of being reported as corrupt, because an Agent may be appending to
// the file while it is scanned. A final line without a trailing newline that
// is fully contained in the file is kept, since it is a complete record that
// simply lacks the newline; the returned count lets callers treat an
// unparsable unterminated tail as an in-progress write.
func ReadLines(path string, size int64) ([][]byte, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()

	limit := int64(InspectWindow)
	if size < limit {
		limit = size
	}
	data := make([]byte, limit)
	n, err := io.ReadFull(f, data)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, 0, err
	}
	data = data[:n]

	var lines [][]byte
	complete := 0
	tail := data
	for {
		i := bytes.IndexByte(tail, '\n')
		if i < 0 {
			break
		}
		lines = append(lines, tail[:i])
		complete++
		tail = tail[i+1:]
	}
	// n < size means the remainder of the file was not read: the tail is a
	// record still being written and must not be parsed.
	if len(tail) > 0 && int64(n) >= size {
		lines = append(lines, tail)
	}
	return lines, complete, nil
}
