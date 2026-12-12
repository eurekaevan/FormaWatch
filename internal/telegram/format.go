package telegram

import (
	"html"
	"strings"
	"unicode/utf8"
)

var (
	htmlTextReplacer = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	htmlAttrReplacer = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
)

// Escape escapes HTML text content for Telegram's HTML parse_mode.
func Escape(s string) string { return htmlTextReplacer.Replace(s) }

// EscapeAttr escapes an HTML attribute value for Telegram's HTML parse_mode.
func EscapeAttr(s string) string { return htmlAttrReplacer.Replace(s) }

func Bold(s string) string   { return "<b>" + Escape(s) + "</b>" }
func Italic(s string) string { return "<i>" + Escape(s) + "</i>" }
func Code(s string) string   { return "<code>" + Escape(s) + "</code>" }

// Quote wraps already-formatted HTML lines in a Telegram blockquote.
func Quote(rawHTML string) string { return "<blockquote>" + rawHTML + "</blockquote>" }

// ExpandableQuote wraps already-formatted HTML in a collapsible Telegram quote.
func ExpandableQuote(rawHTML string) string {
	return "<blockquote expandable>" + rawHTML + "</blockquote>"
}

func Link(label, href string) string {
	return `<a href="` + EscapeAttr(href) + `">` + Escape(label) + `</a>`
}

// UTF16Len returns the number of UTF-16 code units in text.
func UTF16Len(text string) int {
	units := 0
	for _, r := range text {
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	return units
}

// htmlPart consumes a formatting tag, an escaped entity or one visible rune.
// Unknown angle-bracket strings can be player names in older notifications.
func htmlPart(s string) (size int, visible, tag string) {
	if s[0] == '<' {
		if end := strings.IndexByte(s, '>'); end > 0 {
			inner := strings.TrimSpace(s[1:end])
			name := tagName(strings.TrimPrefix(inner, "/"))
			switch name {
			case "a", "b", "strong", "i", "em", "u", "ins", "s", "strike", "del", "code", "pre", "blockquote", "tg-spoiler", "tg-emoji", "span":
				if inner == "/"+name {
					return end + 1, "", inner
				}
				if inner == name || strings.HasPrefix(inner, name+" ") {
					return end + 1, "", name
				}
			}
		}
	}
	if s[0] == '&' {
		if end := entityEnd(s); end > 0 {
			entity := s[:end]
			if strings.HasPrefix(entity, "&#") || entity == "&lt;" || entity == "&gt;" || entity == "&amp;" || entity == "&quot;" {
				return end, html.UnescapeString(entity), ""
			}
		}
	}
	_, size = utf8.DecodeRuneInString(s)
	return size, s[:size], ""
}

func StripHTML(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for len(text) > 0 {
		n, visible, _ := htmlPart(text)
		b.WriteString(visible)
		text = text[n:]
	}
	return b.String()
}

// FitHTML limits visible UTF-16 units and preserves complete tags and entities.
func FitHTML(text string, limit int, suffix string) string {
	if limit <= 0 || UTF16Len(text) <= limit || UTF16Len(StripHTML(text)) <= limit {
		return text
	}
	budget := limit - UTF16Len(suffix)
	if budget <= 0 {
		return truncatePlainUTF16(suffix, limit)
	}
	var stack []string
	var b strings.Builder
	for len(text) > 0 {
		n, visible, tag := htmlPart(text)
		budget -= UTF16Len(visible)
		if budget < 0 {
			break
		}
		if name, close := strings.CutPrefix(tag, "/"); close {
			if idx := lastIndex(stack, name); idx >= 0 {
				stack = stack[:idx]
			}
		} else if tag != "" {
			stack = append(stack, tag)
		}
		b.WriteString(text[:n])
		text = text[n:]
	}
	for j := len(stack) - 1; j >= 0; j-- {
		b.WriteString("</" + stack[j] + ">")
	}
	b.WriteString(suffix)
	return b.String()
}

func tagName(inner string) string {
	inner = strings.TrimSpace(inner)
	end := 0
	for end < len(inner) {
		c := inner[end]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' {
			end++
			continue
		}
		break
	}
	return strings.ToLower(inner[:end])
}

func lastIndex(stack []string, target string) int {
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i] == target {
			return i
		}
	}
	return -1
}

func entityEnd(s string) int {
	// Match short HTML entities like &lt;, &gt;, &amp;, &quot;, &#39;, &#x27;.
	limit := min(len(s), 12)
	for i := 1; i < limit; i++ {
		if s[i] == ';' && i > 1 {
			return i + 1
		}
		c := s[i]
		isValid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '#'
		if !isValid {
			return 0
		}
	}
	return 0
}

func truncatePlainUTF16(text string, limit int) string {
	var b strings.Builder
	used := 0
	for _, r := range text {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if used+w > limit {
			break
		}
		b.WriteRune(r)
		used += w
	}
	return b.String()
}
