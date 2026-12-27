package tooling

import (
	"errors"
	"unicode/utf8"

	"ccdp/internal/protocol"
)

// OutputPage returns a bounded slice without splitting UTF-8 characters.
func OutputPage(text string, offset int64, limit int) (protocol.OutputPage, error) {
	if offset < 0 || offset > int64(len(text)) {
		return protocol.OutputPage{}, errors.New("offset is outside output")
	}
	if limit <= 0 {
		limit = 16 << 10
	}
	limit = min(limit, 64<<10)
	start := int(offset)
	if start < len(text) && !utf8.RuneStart(text[start]) {
		return protocol.OutputPage{}, errors.New("offset is not a UTF-8 boundary")
	}
	end := min(len(text), start+limit)
	for end > start && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	if end == start && start < len(text) {
		_, size := utf8.DecodeRuneInString(text[start:])
		end += size
	}
	return protocol.OutputPage{Text: text[start:end], Next: int64(end), Total: int64(len(text)), More: end < len(text)}, nil
}
