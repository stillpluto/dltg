package tgclient

import (
	"strings"
	"testing"

	"github.com/gotd/td/telegram/message/entity"
	"github.com/gotd/td/telegram/message/styling"
	"github.com/gotd/td/tg"
)

func TestUTF16LenAndValidateText(t *testing.T) {
	// ASCII + 中文(1 UTF-16) + Emoji(2 UTF-16)
	s := "a你🚀"
	if got := UTF16Len(s); got != 4 {
		t.Fatalf("expected UTF16Len=4, got %d", got)
	}
	if err := ValidateText("   \n\t ", MaxTextUTF16, true); err == nil {
		t.Fatal("expected error for whitespace-only required text")
	}
	if err := ValidateText("", MaxCaptionUTF16, false); err != nil {
		t.Fatalf("optional empty caption should pass, got %v", err)
	}
	tooLong := strings.Repeat("🚀", MaxCaptionUTF16/2+1)
	if err := ValidateText(tooLong, MaxCaptionUTF16, false); err == nil {
		t.Fatal("expected error when caption exceeds 1024 UTF-16 units")
	}
}

func TestBuildStyledTextMarkdownAndHTML(t *testing.T) {
	opt, err := BuildStyledText("状态：**正常** snake_case_1 *斜体* `cmd` ~~old~~ [doc](https://example.com) 🚀\n```go\nfmt.Println(1)\n```", "markdown")
	if err != nil {
		t.Fatalf("BuildStyledText markdown: %v", err)
	}
	var eb entity.Builder
	if err := styling.Perform(&eb, opt); err != nil {
		t.Fatalf("Perform markdown: %v", err)
	}
	plain, entities := eb.Complete()
	if !strings.Contains(plain, "snake_case_1") {
		t.Fatalf("underscores should be preserved literally, got %q", plain)
	}
	if len(entities) != 6 {
		t.Fatalf("expected 6 entities (bold, italic, code, strike, textURL, pre), got %d: %#v", len(entities), entities)
	}
	if _, ok := entities[0].(*tg.MessageEntityBold); !ok {
		t.Fatalf("expected bold entity first, got %T", entities[0])
	}
	if _, ok := entities[4].(*tg.MessageEntityTextURL); !ok {
		t.Fatalf("expected textURL entity, got %T", entities[4])
	}
	if pre, ok := entities[5].(*tg.MessageEntityPre); !ok || pre.Language != "go" {
		t.Fatalf("expected go pre entity, got %#v", entities[5])
	}

	// HTML 测试
	htmlOpt, err := BuildStyledText("<b>完成</b> <code>ok</code>", "html")
	if err != nil {
		t.Fatalf("BuildStyledText html: %v", err)
	}
	var ebHTML entity.Builder
	if err := styling.Perform(&ebHTML, htmlOpt); err != nil {
		t.Fatalf("Perform html: %v", err)
	}
	pHTML, eHTML := ebHTML.Complete()
	if pHTML != "完成 ok" || len(eHTML) != 2 {
		t.Fatalf("unexpected html output: text=%q entities=%d", pHTML, len(eHTML))
	}

	// 非法 parse_mode
	if _, err := BuildStyledText("hi", "bbcode"); err == nil {
		t.Fatal("expected error for invalid parse_mode")
	}
}
