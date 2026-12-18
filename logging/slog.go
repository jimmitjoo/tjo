package logging

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
)

// Handler returns a slog.Handler that writes through l. Packages that cannot
// see the application's Logger (jobs, websocket, render and the like) log with
// log/slog, and the app makes this handler the slog default. That also routes
// the standard log package, so third-party log.Print lines land here at INFO.
func (l *Logger) Handler() slog.Handler {
	return &slogHandler{logger: l}
}

type slogHandler struct {
	logger *Logger
	attrs  map[string]interface{}
	group  string // prefix for keys, "a.b." inside WithGroup("a").WithGroup("b")
}

func (h *slogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return fromSlogLevel(level) >= h.logger.GetLevel()
}

func (h *slogHandler) Handle(_ context.Context, r slog.Record) error {
	fields := make(map[string]interface{}, len(h.attrs)+r.NumAttrs())
	for k, v := range h.attrs {
		fields[k] = v
	}
	r.Attrs(func(a slog.Attr) bool {
		addAttr(fields, h.group, a)
		return true
	})
	caller := ""
	if r.PC != 0 {
		f, _ := runtime.CallersFrames([]uintptr{r.PC}).Next()
		caller = fmt.Sprintf("%s:%d", getShortFile(f.File), f.Line)
	}
	h.logger.emit(fromSlogLevel(r.Level), r.Message, fields, caller)
	return nil
}

func (h *slogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := &slogHandler{logger: h.logger, group: h.group, attrs: make(map[string]interface{}, len(h.attrs)+len(attrs))}
	for k, v := range h.attrs {
		next.attrs[k] = v
	}
	for _, a := range attrs {
		addAttr(next.attrs, h.group, a)
	}
	return next
}

func (h *slogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &slogHandler{logger: h.logger, attrs: h.attrs, group: h.group + name + "."}
}

func addAttr(fields map[string]interface{}, prefix string, a slog.Attr) {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		p := prefix
		if a.Key != "" {
			p += a.Key + "."
		}
		for _, ga := range v.Group() {
			addAttr(fields, p, ga)
		}
		return
	}
	if a.Key == "" {
		return
	}
	val := v.Any()
	// An error marshals to {} in JSON, which loses the one thing worth keeping.
	if err, ok := val.(error); ok {
		val = err.Error()
	}
	fields[prefix+a.Key] = val
}

func fromSlogLevel(l slog.Level) LogLevel {
	switch {
	case l >= slog.LevelError:
		return ErrorLevel
	case l >= slog.LevelWarn:
		return WarnLevel
	case l >= slog.LevelInfo:
		return InfoLevel
	case l >= slog.LevelDebug:
		return DebugLevel
	default:
		return TraceLevel
	}
}
