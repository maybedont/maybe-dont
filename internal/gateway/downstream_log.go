package gateway

import (
	"context"
	"log/slog"
	"slices"

	"github.com/maybedont/maybe-dont/internal/redact"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// redactedErrorField returns err as the "error" log field with credentials
// redacted. Every log of a downstream or AI provider error goes through here:
// mcp-go puts the response body in its HTTP errors, net/http quotes the
// request URL with its query, and either can carry a token.
func redactedErrorField(err error) zap.Field {
	return zap.String("error", redact.Text(err.Error()))
}

// newDownstreamSlogLogger returns the logger handed to mcp-go's http and sse
// transports. Without one they log to slog.Default, outside the gateway's log
// configuration and with raw errors that quote the URL and its token.
func newDownstreamSlogLogger(logger *zap.Logger, clientName string) *slog.Logger {
	return slog.New(&redactingZapHandler{logger: logger.With(zap.String("client", clientName))})
}

// redactingZapHandler is a slog.Handler that writes to a zap logger at the
// matching level, with credentials redacted in the message and every
// attribute.
type redactingZapHandler struct {
	logger *zap.Logger
	fields []zap.Field // attributes bound with WithAttrs
	group  string      // key prefix from WithGroup, e.g. "retry."
}

func (h *redactingZapHandler) Enabled(_ context.Context, level slog.Level) bool {
	return h.logger.Core().Enabled(downstreamZapLevel(level))
}

func (h *redactingZapHandler) Handle(_ context.Context, record slog.Record) error {
	entry := h.logger.Check(downstreamZapLevel(record.Level), redact.Text(record.Message))
	if entry == nil {
		return nil
	}
	fields := slices.Clone(h.fields)
	record.Attrs(func(attr slog.Attr) bool {
		fields = appendRedactedAttr(fields, h.group, attr)
		return true
	})
	entry.Write(fields...)
	return nil
}

func (h *redactingZapHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	fields := slices.Clone(h.fields)
	for _, attr := range attrs {
		fields = appendRedactedAttr(fields, h.group, attr)
	}
	return &redactingZapHandler{logger: h.logger, fields: fields, group: h.group}
}

func (h *redactingZapHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &redactingZapHandler{logger: h.logger, fields: h.fields, group: h.group + name + "."}
}

// appendRedactedAttr appends attr as string fields, flattening groups into
// dotted keys. Every value is logged as redacted text, since an error or URL
// value can carry a credential.
func appendRedactedAttr(fields []zap.Field, prefix string, attr slog.Attr) []zap.Field {
	attr.Value = attr.Value.Resolve()
	if attr.Equal(slog.Attr{}) {
		return fields
	}
	if attr.Value.Kind() == slog.KindGroup {
		if attr.Key != "" {
			prefix += attr.Key + "."
		}
		for _, member := range attr.Value.Group() {
			fields = appendRedactedAttr(fields, prefix, member)
		}
		return fields
	}
	return append(fields, zap.String(prefix+attr.Key, redact.Text(attr.Value.String())))
}

// downstreamZapLevel maps an mcp-go slog level to zap, capped at Warn. mcp-go
// logs expected conditions at Error (a failed session DELETE on every close
// of a client whose downstream has gone away), and the gateway keeps Error
// for unexpected problems.
func downstreamZapLevel(level slog.Level) zapcore.Level {
	switch {
	case level >= slog.LevelWarn:
		return zapcore.WarnLevel
	case level >= slog.LevelInfo:
		return zapcore.InfoLevel
	default:
		return zapcore.DebugLevel
	}
}
