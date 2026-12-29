package contextmgr

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const (
	outlineMinOmittedRunes = 500
	maxOutlineHeadings     = 24
	maxOutlineJSONKeys     = 30
	maxHeadingPreviewRunes = 60
)

func buildOmittedOutline(raw string, omittedStartRune, omittedEndRune int) string {
	if omittedEndRune-omittedStartRune < outlineMinOmittedRunes {
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		if idx := buildJSONOutline(trimmed); idx != "" {
			return idx
		}
	}
	return buildMarkdownOutline(raw, omittedStartRune, omittedEndRune)
}

func buildJSONOutline(trimmed string) string {
	dec := json.NewDecoder(strings.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return ""
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return ""
	}
	switch delim {
	case '{':
		var entries []string
		totalKeys := 0
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return ""
			}
			key, ok := keyTok.(string)
			if !ok {
				return ""
			}
			desc, err := describeNextJSONValue(dec)
			if err != nil {
				return ""
			}
			totalKeys++
			if len(entries) < maxOutlineJSONKeys {
				entries = append(entries, fmt.Sprintf("%s(%s)", truncateRunes(key, 40), desc))
			}
		}
		if totalKeys < 2 {
			return ""
		}
		if totalKeys > len(entries) {
			entries = append(entries, fmt.Sprintf("…共 %d 个顶层字段", totalKeys))
		}
		return fmt.Sprintf("[JSON 结构索引（顶层 object，共 %d 个字段）：%s]", totalKeys, strings.Join(entries, ", "))
	case '[':
		count := 0
		var firstKeys []string
		for dec.More() {
			if count == 0 {
				keys, err := inspectFirstArrayObjectKeys(dec)
				if err != nil {
					return ""
				}
				firstKeys = keys
			} else {
				if err := skipJSONValue(dec); err != nil {
					return ""
				}
			}
			count++
		}
		if count < 2 {
			return ""
		}
		if len(firstKeys) > 0 {
			return fmt.Sprintf("[JSON 结构索引（顶层 array，共 %d 项；首项字段：%s）]", count, strings.Join(firstKeys, ", "))
		}
		return fmt.Sprintf("[JSON 结构索引（顶层 array，共 %d 项）]", count)
	default:
		return ""
	}
}

func describeNextJSONValue(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	switch val := tok.(type) {
	case json.Delim:
		switch val {
		case '{':
			keys := 0
			for dec.More() {
				if _, err := dec.Token(); err != nil {
					return "", err
				}
				if err := skipJSONValue(dec); err != nil {
					return "", err
				}
				keys++
			}
			if _, err := dec.Token(); err != nil {
				return "", err
			}
			return fmt.Sprintf("object,%d keys", keys), nil
		case '[':
			items := 0
			for dec.More() {
				if err := skipJSONValue(dec); err != nil {
					return "", err
				}
				items++
			}
			if _, err := dec.Token(); err != nil {
				return "", err
			}
			return fmt.Sprintf("array,%d", items), nil
		default:
			return "", fmt.Errorf("unexpected delim")
		}
	case string:
		return "string", nil
	case float64:
		return "number", nil
	case bool:
		return "bool", nil
	case nil:
		return "null", nil
	default:
		return "value", nil
	}
}

func inspectFirstArrayObjectKeys(dec *json.Decoder) ([]string, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil, nil
	}
	switch delim {
	case '{':
		var keys []string
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			if key, ok := keyTok.(string); ok && len(keys) < 12 {
				keys = append(keys, truncateRunes(key, 32))
			}
			if err := skipJSONValue(dec); err != nil {
				return nil, err
			}
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return keys, nil
	case '[':
		for dec.More() {
			if err := skipJSONValue(dec); err != nil {
				return nil, err
			}
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return nil, nil
	default:
		return nil, nil
	}
}

func skipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if _, ok := tok.(json.Delim); !ok {
		return nil
	}
	depth := 1
	for depth > 0 {
		next, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		if delim, ok := next.(json.Delim); ok {
			switch delim {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return nil
}

func buildMarkdownOutline(raw string, omittedStartRune, omittedEndRune int) string {
	type headingItem struct {
		offset int
		text   string
	}
	var items []headingItem
	totalInOmitted := 0
	inFence := false
	fenceChar := byte(0)
	runePos := 0
	rest := raw
	for len(rest) > 0 {
		nl := strings.IndexByte(rest, '\n')
		var line string
		var lineLenBytes int
		if nl >= 0 {
			line = rest[:nl]
			lineLenBytes = nl + 1
		} else {
			line = rest
			lineLenBytes = len(rest)
		}
		lineRunes := utf8.RuneCountInString(rest[:lineLenBytes])
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			marker := trimmed[0]
			if !inFence {
				inFence = true
				fenceChar = marker
			} else if marker == fenceChar {
				inFence = false
				fenceChar = 0
			}
		} else if !inFence && runePos >= omittedStartRune && runePos < omittedEndRune {
			if heading, ok := parseMarkdownHeading(trimmed); ok {
				totalInOmitted++
				if len(items) < maxOutlineHeadings {
					items = append(items, headingItem{offset: runePos, text: heading})
				}
			}
		}
		runePos += lineRunes
		rest = rest[lineLenBytes:]
		if runePos >= omittedEndRune {
			break
		}
	}
	if totalInOmitted < 2 {
		return ""
	}
	var builder strings.Builder
	fmt.Fprintf(&builder, "[省略区标题大纲（共 %d 节，可用 offset 定点 context_read）：", totalInOmitted)
	for _, item := range items {
		fmt.Fprintf(&builder, "\n- offset=%d: %s", item.offset, item.text)
	}
	if totalInOmitted > len(items) {
		fmt.Fprintf(&builder, "\n- …其余 %d 节已省略", totalInOmitted-len(items))
	}
	builder.WriteString("]")
	return builder.String()
}

func parseMarkdownHeading(trimmed string) (string, bool) {
	hashes := 0
	for hashes < len(trimmed) && hashes < 4 && trimmed[hashes] == '#' {
		hashes++
	}
	if hashes == 0 || hashes >= len(trimmed) || trimmed[hashes] != ' ' {
		return "", false
	}
	title := strings.TrimSpace(trimmed[hashes+1:])
	title = strings.TrimRight(title, "# ")
	if title == "" {
		return "", false
	}
	return strings.Repeat("#", hashes) + " " + truncateRunes(title, maxHeadingPreviewRunes), true
}

func truncateRunes(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	count := 0
	for idx := range text {
		if count == limit {
			return text[:idx] + "…"
		}
		count++
	}
	return text
}
