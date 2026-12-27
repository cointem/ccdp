package prompt

import (
	"errors"
	"testing"

	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
)

func TestBuildReadsFrozenImageOnce(t *testing.T) {
	cfg := config.Default()
	history := []messages.Message{{Role: messages.RoleUser, Content: "![x](x.png)", ImagesFrozen: true, ImageAttachments: []messages.ImageAttachment{{Path: "x.png"}}}}
	calls := 0
	req, err := Build(cfg, cfg.Model, "sys", history, nil, func(messages.ImageAttachment) ([]byte, error) { calls++; return []byte("image"), nil })
	if err != nil || calls != 1 {
		t.Fatalf("reads=%d err=%v", calls, err)
	}
	parts, ok := req.Messages[1].Content.([]llm.ContentPart)
	if !ok || len(parts) != 1 || parts[0].ImageURL == nil {
		t.Fatalf("parts: %+v", parts)
	}
	missing := errors.New("missing blob")
	_, err = Build(cfg, cfg.Model, "sys", history, nil, func(messages.ImageAttachment) ([]byte, error) { return nil, missing })
	if !errors.Is(err, missing) {
		t.Fatalf("missing attachment error: %v", err)
	}
}
