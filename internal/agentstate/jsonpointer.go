package agentstate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ValidateJSONPointer checks an RFC 6901 pointer used by a declared attachment
// reference. The empty pointer (the whole record) is not a string node and is
// rejected.
func ValidateJSONPointer(pointer string) error {
	if pointer == "" || pointer[0] != '/' {
		return errors.New("JSON 指针必须以 / 开头")
	}
	for _, token := range strings.Split(pointer[1:], "/") {
		for i := 0; i < len(token); i++ {
			if token[i] != '~' {
				continue
			}
			if i+1 >= len(token) || (token[i+1] != '0' && token[i+1] != '1') {
				return errors.New("JSON 指针含有无效的转义")
			}
			i++
		}
	}
	return nil
}

func decodeJSONPointerToken(token string) string {
	if !strings.Contains(token, "~") {
		return token
	}
	token = strings.ReplaceAll(token, "~1", "/")
	return strings.ReplaceAll(token, "~0", "~")
}

func encodeJSONPointerToken(token string) string {
	token = strings.ReplaceAll(token, "~", "~0")
	return strings.ReplaceAll(token, "/", "~1")
}

// JSONPointer builds an RFC 6901 pointer from decoded object keys and array
// indices. Adapters use it while walking a record; text that merely looks like
// a path is never turned into a pointer.
func JSONPointer(tokens ...string) string {
	var b strings.Builder
	for _, token := range tokens {
		b.WriteByte('/')
		b.WriteString(encodeJSONPointerToken(token))
	}
	return b.String()
}

// WalkJSONPointers visits every value of a valid JSON document with its exact
// RFC 6901 pointer. A true return from visit stops the walk. The document is
// decoded once; the caller bounds it with ReadLine before calling.
func WalkJSONPointers(data []byte, visit func(pointer string, value any) bool) error {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	var walk func(prefix string, current any) bool
	walk = func(prefix string, current any) bool {
		if visit(prefix, current) {
			return true
		}
		switch current := current.(type) {
		case map[string]any:
			for key, child := range current {
				if walk(prefix+JSONPointer(key), child) {
					return true
				}
			}
		case []any:
			for index, child := range current {
				if walk(prefix+"/"+strconv.Itoa(index), child) {
					return true
				}
			}
		}
		return false
	}
	walk("", value)
	return nil
}

// FindJSONPointerString locates the string value a pointer names. It returns
// the byte span of the encoded string token (including quotes) and the decoded
// value. found is false when the path does not exist; a path that exists but
// is not a string is an error.
func FindJSONPointerString(data []byte, pointer string) (span Span, value string, found bool, err error) {
	if err := ValidateJSONPointer(pointer); err != nil {
		return Span{}, "", false, err
	}
	tokens := make([]string, 0, strings.Count(pointer, "/"))
	for _, token := range strings.Split(pointer[1:], "/") {
		tokens = append(tokens, decodeJSONPointerToken(token))
	}
	scanner := jsonSpanScanner{data: data}
	return scanner.resolve(0, tokens)
}

type jsonSpanScanner struct{ data []byte }

func (s *jsonSpanScanner) skipSpace(index int) int {
	for index < len(s.data) {
		switch s.data[index] {
		case ' ', '\t', '\r', '\n':
			index++
		default:
			return index
		}
	}
	return index
}

// resolve walks the value at index along tokens and returns the encoded string
// span when the full pointer names a string.
func (s *jsonSpanScanner) resolve(index int, tokens []string) (Span, string, bool, error) {
	index = s.skipSpace(index)
	if index >= len(s.data) {
		return Span{}, "", false, errors.New("JSON 记录为空")
	}
	if len(tokens) == 0 {
		return s.spanOfString(index)
	}
	switch s.data[index] {
	case '{':
		cursor := s.skipSpace(index + 1)
		for cursor < len(s.data) && s.data[cursor] != '}' {
			keySpan, key, found, err := s.spanOfString(cursor)
			if err != nil || !found {
				return Span{}, "", false, errors.New("JSON 成员名无效")
			}
			cursor = s.skipSpace(keySpan.End)
			if cursor >= len(s.data) || s.data[cursor] != ':' {
				return Span{}, "", false, errors.New("JSON 成员缺少冒号")
			}
			cursor = s.skipSpace(cursor + 1)
			if key == tokens[0] {
				if len(tokens) == 1 {
					return s.spanOfString(cursor)
				}
				return s.resolve(cursor, tokens[1:])
			}
			next, err := s.skipValue(cursor)
			if err != nil {
				return Span{}, "", false, err
			}
			cursor = s.skipSpace(next)
			if cursor < len(s.data) && s.data[cursor] == ',' {
				cursor = s.skipSpace(cursor + 1)
				continue
			}
			if cursor < len(s.data) && s.data[cursor] == '}' {
				break
			}
			return Span{}, "", false, errors.New("JSON 对象格式错误")
		}
		return Span{}, "", false, nil
	case '[':
		want, err := strconv.Atoi(tokens[0])
		if err != nil || want < 0 {
			return Span{}, "", false, nil
		}
		cursor := s.skipSpace(index + 1)
		position := 0
		for cursor < len(s.data) && s.data[cursor] != ']' {
			if position == want {
				if len(tokens) == 1 {
					return s.spanOfString(cursor)
				}
				return s.resolve(cursor, tokens[1:])
			}
			next, err := s.skipValue(cursor)
			if err != nil {
				return Span{}, "", false, err
			}
			cursor = s.skipSpace(next)
			if cursor < len(s.data) && s.data[cursor] == ',' {
				cursor = s.skipSpace(cursor + 1)
				position++
				continue
			}
			if cursor < len(s.data) && s.data[cursor] == ']' {
				break
			}
			return Span{}, "", false, errors.New("JSON 数组格式错误")
		}
		return Span{}, "", false, nil
	}
	return Span{}, "", false, nil
}

func (s *jsonSpanScanner) spanOfString(index int) (Span, string, bool, error) {
	if index >= len(s.data) || s.data[index] != '"' {
		return Span{}, "", false, errors.New("JSON 指针目标不是字符串")
	}
	end := stringTokenEnd(s.data, index)
	if end < 0 {
		return Span{}, "", false, errors.New("无法定位 JSON 字符串结尾")
	}
	var value string
	if err := json.Unmarshal(s.data[index:end+1], &value); err != nil {
		return Span{}, "", false, err
	}
	return Span{Start: index, End: end + 1}, value, true, nil
}

func (s *jsonSpanScanner) skipValue(index int) (int, error) {
	if index >= len(s.data) {
		return index, errors.New("JSON 值缺失")
	}
	switch s.data[index] {
	case '"':
		end := stringTokenEnd(s.data, index)
		if end < 0 {
			return index, errors.New("无法定位 JSON 字符串结尾")
		}
		return end + 1, nil
	case '{':
		cursor := s.skipSpace(index + 1)
		for cursor < len(s.data) && s.data[cursor] != '}' {
			keySpan, _, found, err := s.spanOfString(cursor)
			if err != nil || !found {
				return index, errors.New("JSON 成员名无效")
			}
			cursor = s.skipSpace(keySpan.End)
			if cursor >= len(s.data) || s.data[cursor] != ':' {
				return index, errors.New("JSON 成员缺少冒号")
			}
			cursor = s.skipSpace(cursor + 1)
			next, err := s.skipValue(cursor)
			if err != nil {
				return index, err
			}
			cursor = s.skipSpace(next)
			if cursor < len(s.data) && s.data[cursor] == ',' {
				cursor = s.skipSpace(cursor + 1)
				continue
			}
			if cursor < len(s.data) && s.data[cursor] == '}' {
				break
			}
			return index, errors.New("JSON 对象格式错误")
		}
		if cursor >= len(s.data) {
			return index, errors.New("JSON 对象未结束")
		}
		return cursor + 1, nil
	case '[':
		cursor := s.skipSpace(index + 1)
		for cursor < len(s.data) && s.data[cursor] != ']' {
			next, err := s.skipValue(cursor)
			if err != nil {
				return index, err
			}
			cursor = s.skipSpace(next)
			if cursor < len(s.data) && s.data[cursor] == ',' {
				cursor = s.skipSpace(cursor + 1)
				continue
			}
			if cursor < len(s.data) && s.data[cursor] == ']' {
				break
			}
			return index, errors.New("JSON 数组格式错误")
		}
		if cursor >= len(s.data) {
			return index, errors.New("JSON 数组未结束")
		}
		return cursor + 1, nil
	default:
		for cursor := index; cursor < len(s.data); cursor++ {
			switch s.data[cursor] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				return cursor, nil
			}
		}
		return len(s.data), nil
	}
}

// PatchJSONPointerStrings verifies and replaces the string values named by the
// declared rewrites. Every declaration must exist and match its source value;
// a rewrite with an empty TargetValue is verified only. Only the declared
// string nodes change; every other byte is preserved verbatim.
func PatchJSONPointerStrings(record []byte, rewrites []AttachmentRewrite) ([]byte, error) {
	if len(rewrites) == 0 {
		return record, nil
	}
	type edit struct {
		span Span
		text []byte
	}
	var edits []edit
	for _, rewrite := range rewrites {
		span, value, found, err := FindJSONPointerString(record, rewrite.Pointer)
		if err != nil {
			return nil, fmt.Errorf("%w：%v", ErrAttachmentRefMismatch, err)
		}
		if !found || value != rewrite.SourceValue {
			return nil, fmt.Errorf("%w：声明的附件引用不存在或源值不匹配", ErrAttachmentRefMismatch)
		}
		if rewrite.TargetValue == "" || rewrite.TargetValue == value {
			continue
		}
		encoded, err := EncodeJSONString(rewrite.TargetValue)
		if err != nil {
			return nil, fmt.Errorf("%w：无法编码目标附件路径", ErrAttachmentRefMismatch)
		}
		edits = append(edits, edit{span: span, text: encoded})
	}
	if len(edits) == 0 {
		return record, nil
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].span.Start < edits[j].span.Start })
	var out bytes.Buffer
	out.Grow(len(record) + len(edits)*16)
	last := 0
	for i, edit := range edits {
		if i > 0 && edit.span.Start < edits[i-1].span.End {
			return nil, fmt.Errorf("%w：声明的附件引用重叠", ErrAttachmentRefMismatch)
		}
		out.Write(record[last:edit.span.Start])
		out.Write(edit.text)
		last = edit.span.End
	}
	out.Write(record[last:])
	result := out.Bytes()
	if !json.Valid(result) {
		return nil, fmt.Errorf("%w：重写后的记录不是合法 JSON", ErrAttachmentRefMismatch)
	}
	return result, nil
}
