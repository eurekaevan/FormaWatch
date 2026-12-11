package telegram

import (
	"strings"
	"unicode/utf8"
)

var (
	htmlTextReplacer = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	htmlAttrReplacer = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	htmlUnescaper    = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'", "&amp;", "&")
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

// StripHTML removes HTML tags and decodes common Telegram HTML entities.
func StripHTML(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		if text[i] == '<' {
			if end := strings.IndexByte(text[i+1:], '>'); end >= 0 {
				i += end + 2
				continue
			}
		}
		b.WriteByte(text[i])
		i++
	}
	return htmlUnescaper.Replace(b.String())
}

// FitHTML truncates text to at most limit UTF-16 code units without splitting
// HTML tags or entities, closing any open tags before appending suffix.
func FitHTML(text string, limit int, suffix string) string {
	if limit <= 0 || UTF16Len(text) <= limit {
		return text
	}
	suffixLen := UTF16Len(suffix)
	if suffixLen >= limit {
		return truncatePlainUTF16(suffix, limit)
	}
	budget := limit - suffixLen
	var b strings.Builder
	var stack []string
	used := 0
	closingLen := func(extra string) int {
		n := 0
		for _, tag := range stack {
			n += len(tag) + 3 // "</" + tag + ">"
		}
		if extra != "" {
			n += len(extra) + 3
		}
		return n
	}
	for i := 0; i < len(text); {
		if text[i] == '<' {
			if end := strings.IndexByte(text[i+1:], '>'); end >= 0 {
				tok := text[i : i+end+2]
				tokLen := UTF16Len(tok)
				inner := strings.TrimSpace(text[i+1 : i+end+1])
				if strings.HasPrefix(inner, "/") {
					name := tagName(inner[1:])
					if used+tokLen > budget {
						break
					}
					if idx := lastIndex(stack, name); idx >= 0 {
						stack = stack[:idx]
					}
					b.WriteString(tok)
					used += tokLen
					i += len(tok)
					continue
				}
				name := tagName(inner)
				extra := ""
				if name != "" && !strings.HasSuffix(inner, "/") {
					extra = name
				}
				if used+tokLen+closingLen(extra) > budget {
					break
				}
				if extra != "" {
					stack = append(stack, extra)
				}
				b.WriteString(tok)
				used += tokLen
				i += len(tok)
				continue
			}
		}
		if text[i] == '&' {
			if end := entityEnd(text[i:]); end > 0 {
				tok := text[i : i+end]
				tokLen := UTF16Len(tok)
				if used+tokLen+closingLen("") > budget {
					break
				}
				b.WriteString(tok)
				used += tokLen
				i += end
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if used+w+closingLen("") > budget {
			break
		}
		b.WriteString(text[i : i+size])
		used += w
		i += size
	}
	for j := len(stack) - 1; j >= 0; j-- {
		b.WriteString("</")
		b.WriteString(stack[j])
		b.WriteByte('>')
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
	limit := min(len(s), 10)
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
