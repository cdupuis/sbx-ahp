package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	acp "github.com/coder/acp-go-sdk"
)

// acpLogger wraps the gateway's handler for the ACP SDK. The SDK logs
// agent-controlled values (raw lines, ids, methods, and errors that quote
// them), so every record goes to debug, keeps only an allowlist of
// attributes, and reduces errors to a class that carries no agent text.
func acpLogger(base slog.Handler) *slog.Logger {
	return slog.New(&acpHandler{base: base})
}

var keptAttrs = map[string]bool{"err": true, "cause": true, "capacity": true, "queued": true, "queue_len": true}

const maxAttrBytes = 200

type acpHandler struct {
	base    slog.Handler
	attrs   []slog.Attr
	inGroup bool
}

func (h *acpHandler) Enabled(ctx context.Context, _ slog.Level) bool {
	return h.base.Enabled(ctx, slog.LevelDebug)
}

func keep(a slog.Attr) (slog.Attr, bool) {
	if !keptAttrs[a.Key] {
		return a, false
	}
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindInt64, slog.KindUint64, slog.KindFloat64, slog.KindBool, slog.KindDuration:
		return slog.Attr{Key: a.Key, Value: v}, true
	}
	if a.Key == "err" || a.Key == "cause" {
		return slog.String(a.Key, errorClass(v)), true
	}
	return a, false
}

func errorClass(v slog.Value) string {
	err, ok := v.Any().(error)
	if !ok {
		return "redacted"
	}
	var rerr *acp.RequestError
	if errors.As(err, &rerr) {
		return fmt.Sprintf("acp error %d", rerr.Code)
	}
	s := fmt.Sprintf("%T", err)
	if len(s) > maxAttrBytes {
		s = s[:maxAttrBytes]
	}
	return s
}

func (h *acpHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, slog.LevelDebug, r.Message, r.PC)
	out.AddAttrs(slog.String("component", "acp"))
	out.AddAttrs(h.attrs...)
	if !h.inGroup {
		r.Attrs(func(a slog.Attr) bool {
			if k, ok := keep(a); ok {
				out.AddAttrs(k)
			}
			return true
		})
	}
	return h.base.Handle(ctx, out)
}

func (h *acpHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := &acpHandler{base: h.base, attrs: append([]slog.Attr{}, h.attrs...), inGroup: h.inGroup}
	if !h.inGroup {
		for _, a := range attrs {
			if k, ok := keep(a); ok {
				next.attrs = append(next.attrs, k)
			}
		}
	}
	return next
}

// WithGroup drops every attribute added inside the group.
func (h *acpHandler) WithGroup(string) slog.Handler {
	return &acpHandler{base: h.base, attrs: h.attrs, inGroup: true}
}
