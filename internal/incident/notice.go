package incident

import (
	"context"
	"strings"
)

// noticeApp identifies the app whose diagnostics a notice can contain.
// A hold includes its workload after the app name.
func noticeApp(key string) string {
	kind, subject, _ := strings.Cut(key, ":")
	switch kind {
	case "app", "skip":
		return subject
	case "hold":
		app, _, _ := strings.Cut(subject, "/")
		return app
	}
	return ""
}

// NoticeText prepares person-facing fields before any leg truncates or sends
// them. If the inputs cannot be checked, the caller sends a generic notice
// with the incident number and transition so the page still gets through.
func NoticeText(ctx context.Context, src Sources, key, subject, body string) (string, string, bool) {
	if src.Store == nil || src.Secrets == nil {
		return "", "", false
	}
	c := collection{src: src, e: &Evidence{}}
	c.loadRedactor(ctx, noticeApp(key))
	if c.omit {
		return "", "", false
	}
	subject, body = c.redact.String(subject), c.redact.String(body)
	found := map[string]bool{}
	c.redact.findTextLeaks(subject, found)
	c.redact.findTextLeaks(body, found)
	if len(found) != 0 {
		return "", "", false
	}
	return subject, body, true
}
