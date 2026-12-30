// Package logging provides structured slog configuration, color mode resolution,
// and an ANSI-colored console text handler shared across local and server binaries.
package logging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
)

// DefaultLogColor controls whether colored console logs and startup banners
// are enabled in "auto" mode. Defaults to "true" for local development;
// production builds override it to "false" via:
//
//	-ldflags "-X github.com/lucasdevco/tokenhub/internal/infra/logging.DefaultLogColor=false"
var DefaultLogColor = "true"

// LoggerOptions configures slog output format, color mode, level, and sinks.
type LoggerOptions struct {
	Format     string    // "json" or "text" (defaults to "text")
	Color      string    // "auto" (default), "always", or "never"
	Level      slog.Leveler
	Output     io.Writer // console output (defaults to os.Stderr)
	FileOutput io.Writer // optional plain file sink (never receives ANSI colors)
}

// ValidColorMode reports whether mode is an accepted color toggle value.
func ValidColorMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "auto", "always", "never", "true", "false", "on", "off":
		return true
	default:
		return false
	}
}

// ResolveColor determines whether ANSI color output should be enabled for w
// given an explicit mode (or TOKENHUB_LOG_COLOR env fallback) and DefaultLogColor.
func ResolveColor(mode string, w io.Writer) bool {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "" {
		m = strings.ToLower(strings.TrimSpace(os.Getenv("TOKENHUB_LOG_COLOR")))
	}
	switch m {
	case "always", "true", "on", "1":
		return true
	case "never", "false", "off", "0":
		return false
	default:
		return strings.EqualFold(strings.TrimSpace(DefaultLogColor), "true") && supportsColor(w)
	}
}

func supportsColor(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" || strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return false
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// NewLogger constructs a structured *slog.Logger without modifying global state.
func NewLogger(opts LoggerOptions) *slog.Logger {
	out := opts.Output
	if out == nil {
		out = os.Stderr
	}
	level := opts.Level
	if level == nil {
		level = slog.LevelInfo
	}
	handlerOpts := &slog.HandlerOptions{Level: level}
	if strings.EqualFold(strings.TrimSpace(opts.Format), "json") {
		sink := out
		if opts.FileOutput != nil {
			sink = io.MultiWriter(out, opts.FileOutput)
		}
		return slog.New(slog.NewJSONHandler(sink, handlerOpts))
	}

	var consoleHandler slog.Handler
	if ResolveColor(opts.Color, out) {
		consoleHandler = newColorTextHandler(out, level)
	} else {
		consoleHandler = slog.NewTextHandler(out, handlerOpts)
	}
	if opts.FileOutput != nil {
		fileHandler := slog.NewTextHandler(opts.FileOutput, handlerOpts)
		return slog.New(multiHandler{handlers: []slog.Handler{consoleHandler, fileHandler}})
	}
	return slog.New(consoleHandler)
}

const (
	ansiReset     = "\x1b[0m"
	ansiDim       = "\x1b[2m"
	ansiBoldWhite = "\x1b[1;37m"
	ansiGreen     = "\x1b[32m"
	ansiYellow    = "\x1b[33m"
	ansiBoldRed   = "\x1b[1;31m"
	ansiMagenta   = "\x1b[35m"
	ansiCyan      = "\x1b[36m"
)

type colorTextHandler struct {
	mu     *sync.Mutex
	out    io.Writer
	level  slog.Leveler
	attrs  []slog.Attr
	groups []string
}

func newColorTextHandler(out io.Writer, level slog.Leveler) *colorTextHandler {
	return &colorTextHandler{
		mu:    &sync.Mutex{},
		out:   out,
		level: level,
	}
}

func (h *colorTextHandler) Enabled(_ context.Context, lvl slog.Level) bool {
	return lvl >= h.level.Level()
}

func (h *colorTextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	next := make([]slog.Attr, len(h.attrs), len(h.attrs)+len(attrs))
	copy(next, h.attrs)
	prefix := strings.Join(h.groups, ".")
	for _, a := range attrs {
		if prefix != "" && a.Key != "" {
			a.Key = prefix + "." + a.Key
		}
		next = append(next, a)
	}
	return &colorTextHandler{
		mu:     h.mu,
		out:    h.out,
		level:  h.level,
		attrs:  next,
		groups: h.groups,
	}
}

func (h *colorTextHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	nextGroups := make([]string, len(h.groups)+1)
	copy(nextGroups, h.groups)
	nextGroups[len(h.groups)] = name
	return &colorTextHandler{
		mu:     h.mu,
		out:    h.out,
		level:  h.level,
		attrs:  h.attrs,
		groups: nextGroups,
	}
}

func (h *colorTextHandler) Handle(_ context.Context, r slog.Record) error {
	var buf bytes.Buffer
	if !r.Time.IsZero() {
		buf.WriteString(ansiDim)
		buf.WriteString(r.Time.Format("15:04:05.000"))
		buf.WriteString(ansiReset)
		buf.WriteByte(' ')
	}
	buf.WriteString(formatColoredLevel(r.Level))
	buf.WriteByte(' ')
	buf.WriteString(ansiBoldWhite)
	buf.WriteString(r.Message)
	buf.WriteString(ansiReset)

	for _, a := range h.attrs {
		appendColoredAttr(&buf, "", a)
	}
	prefix := strings.Join(h.groups, ".")
	r.Attrs(func(a slog.Attr) bool {
		appendColoredAttr(&buf, prefix, a)
		return true
	})
	buf.WriteByte('\n')

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := h.out.Write(buf.Bytes())
	return err
}

func formatColoredLevel(lvl slog.Level) string {
	switch {
	case lvl >= slog.LevelError:
		return ansiBoldRed + "ERROR" + ansiReset
	case lvl >= slog.LevelWarn:
		return ansiYellow + "WARN " + ansiReset
	case lvl >= slog.LevelInfo:
		return ansiGreen + "INFO " + ansiReset
	default:
		return ansiMagenta + "DEBUG" + ansiReset
	}
}

func appendColoredAttr(buf *bytes.Buffer, prefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	key := a.Key
	if prefix != "" {
		if key != "" {
			key = prefix + "." + key
		} else {
			key = prefix
		}
	}
	if a.Value.Kind() == slog.KindGroup {
		for _, sub := range a.Value.Group() {
			appendColoredAttr(buf, key, sub)
		}
		return
	}
	if key == "" {
		return
	}
	valStr := formatAttrValue(a.Value)
	buf.WriteByte(' ')
	buf.WriteString(ansiCyan)
	buf.WriteString(key)
	buf.WriteString(ansiDim)
	buf.WriteByte('=')
	buf.WriteString(ansiReset)
	if key == "err" || key == "error" || strings.HasSuffix(key, ".err") || strings.HasSuffix(key, ".error") {
		buf.WriteString(ansiBoldRed)
		buf.WriteString(valStr)
		buf.WriteString(ansiReset)
	} else {
		buf.WriteString(valStr)
	}
}

func formatAttrValue(v slog.Value) string {
	var raw string
	switch v.Kind() {
	case slog.KindString:
		raw = v.String()
	case slog.KindInt64:
		return strconv.FormatInt(v.Int64(), 10)
	case slog.KindUint64:
		return strconv.FormatUint(v.Uint64(), 10)
	case slog.KindFloat64:
		return strconv.FormatFloat(v.Float64(), 'g', -1, 64)
	case slog.KindBool:
		return strconv.FormatBool(v.Bool())
	case slog.KindDuration:
		return v.Duration().String()
	case slog.KindTime:
		return v.Time().Format("2006-01-02T15:04:05.000Z07:00")
	default:
		raw = fmt.Sprint(v.Any())
	}
	if raw == "" || strings.ContainsAny(raw, " \t\r\n\"=") {
		return strconv.Quote(raw)
	}
	return raw
}

type multiHandler struct {
	handlers []slog.Handler
}

func (m multiHandler) Enabled(ctx context.Context, lvl slog.Level) bool {
	for _, h := range m.handlers {
		if h.Enabled(ctx, lvl) {
			return true
		}
	}
	return false
}

func (m multiHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range m.handlers {
		if h.Enabled(ctx, r.Level) {
			if err := h.Handle(ctx, r.Clone()); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (m multiHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := make([]slog.Handler, len(m.handlers))
	for i, h := range m.handlers {
		next[i] = h.WithAttrs(attrs)
	}
	return multiHandler{handlers: next}
}

func (m multiHandler) WithGroup(name string) slog.Handler {
	next := make([]slog.Handler, len(m.handlers))
	for i, h := range m.handlers {
		next[i] = h.WithGroup(name)
	}
	return multiHandler{handlers: next}
}
