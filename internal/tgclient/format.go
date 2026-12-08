package tgclient

import (
	"fmt"
	"strings"
	"unicode/utf16"

	"github.com/gotd/td/telegram/message/entity"
	"github.com/gotd/td/telegram/message/html"
	"github.com/gotd/td/telegram/message/styling"
	"github.com/pluto/dltg/internal/service"
)

const (
	MaxTextUTF16    = 4096
	MaxCaptionUTF16 = 1024
)

// UTF16Len 计算字符串在 Telegram MTProto 协议下的 UTF-16 码元长度。
func UTF16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// ValidateParseMode 校验消息解析模式。
func ValidateParseMode(mode string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "" {
		m = "plain"
	}
	switch m {
	case "plain", "markdown", "html":
		return m, nil
	default:
		return "", service.NewInvalidRequestError(fmt.Sprintf("unsupported parse_mode %q: must be plain, markdown, or html", mode))
	}
}

// ValidateText 校验文本非空且不超过 maxUTF16 限制。
func ValidateText(text string, maxUTF16 int, required bool) error {
	if strings.TrimSpace(text) == "" {
		if required {
			return service.NewInvalidRequestError("text must not be empty")
		}
		return nil
	}
	if n := UTF16Len(text); n > maxUTF16 {
		return service.NewInvalidRequestError(fmt.Sprintf("text exceeds maximum %d UTF-16 code units (got %d)", maxUTF16, n))
	}
	return nil
}

// BuildStyledText 将文本与 parse_mode 转换为 gotd StyledTextOption。
func BuildStyledText(text, parseMode string) (styling.StyledTextOption, error) {
	mode, err := ValidateParseMode(parseMode)
	if err != nil {
		return styling.StyledTextOption{}, err
	}
	switch mode {
	case "plain":
		return styling.Plain(text), nil
	case "html":
		// 先试跑一次确保无效 HTML 可以在校验阶段或构建阶段捕获
		var probe entity.Builder
		if err := html.HTML(strings.NewReader(text), &probe, html.Options{}); err != nil {
			return styling.StyledTextOption{}, service.NewInvalidRequestError(fmt.Sprintf("invalid html formatting: %v", err))
		}
		return html.String(nil, text), nil
	case "markdown":
		return styling.Custom(func(eb *entity.Builder) error {
			parseMarkdownInto(eb, text)
			return nil
		}), nil
	default:
		return styling.Plain(text), nil
	}
}

// parseMarkdownInto 解析常用 Markdown 子集并写入 entity.Builder：
// 支持 ```lang\ncode\n```、`code`、**bold**、*italic*、~~strike~~、[text](url)。
// 刻意保留普通下划线 _ 不作斜体，避免告警文本中的变量名/文件名被意外吞掉。
func parseMarkdownInto(eb *entity.Builder, src string) {
	i := 0
	for i < len(src) {
		// 1. 多行代码块 ```...```
		if strings.HasPrefix(src[i:], "```") {
			if end := strings.Index(src[i+3:], "```"); end >= 0 {
				block := src[i+3 : i+3+end]
				lang := ""
				code := block
				if nl := strings.IndexByte(block, '\n'); nl >= 0 {
					candLang := strings.TrimSpace(block[:nl])
					if !strings.ContainsAny(candLang, " \t`") {
						lang = candLang
						code = block[nl+1:]
					}
				}
				code = strings.TrimSuffix(code, "\n")
				eb.Pre(code, lang)
				i = i + 3 + end + 3
				continue
			}
		}

		// 2. 行内代码 `...`
		if src[i] == '`' {
			if end := strings.IndexByte(src[i+1:], '`'); end > 0 {
				eb.Code(src[i+1 : i+1+end])
				i = i + 1 + end + 1
				continue
			}
		}

		// 3. 链接 [label](url)
		if src[i] == '[' {
			if closeBracket := strings.IndexByte(src[i+1:], ']'); closeBracket > 0 {
				labelEnd := i + 1 + closeBracket
				if labelEnd+1 < len(src) && src[labelEnd+1] == '(' {
					if closeParen := strings.IndexByte(src[labelEnd+2:], ')'); closeParen > 0 {
						label := src[i+1 : labelEnd]
						link := strings.TrimSpace(src[labelEnd+2 : labelEnd+2+closeParen])
						if strings.HasPrefix(link, "http://") || strings.HasPrefix(link, "https://") || strings.HasPrefix(link, "tg://") {
							eb.TextURL(label, link)
							i = labelEnd + 2 + closeParen + 1
							continue
						}
					}
				}
			}
		}

		// 4. 粗体 **...**
		if strings.HasPrefix(src[i:], "**") {
			if end := strings.Index(src[i+2:], "**"); end > 0 {
				eb.Bold(src[i+2 : i+2+end])
				i = i + 2 + end + 2
				continue
			}
		}

		// 5. 删除线 ~~...~~
		if strings.HasPrefix(src[i:], "~~") {
			if end := strings.Index(src[i+2:], "~~"); end > 0 {
				eb.Strike(src[i+2 : i+2+end])
				i = i + 2 + end + 2
				continue
			}
		}

		// 6. 斜体 *...*
		if src[i] == '*' {
			if end := strings.IndexByte(src[i+1:], '*'); end > 0 {
				inner := src[i+1 : i+1+end]
				if !strings.HasPrefix(inner, " ") && !strings.HasSuffix(inner, " ") {
					eb.Italic(inner)
					i = i + 1 + end + 1
					continue
				}
			}
		}

		// 普通字符，向前推进直到下一个潜在标记
		next := nextSpecialIndex(src, i+1)
		eb.Plain(src[i:next])
		i = next
	}
}

func nextSpecialIndex(s string, start int) int {
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '`', '[', '*', '~':
			return i
		}
	}
	return len(s)
}
