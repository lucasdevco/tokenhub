package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestNewLoggerFormats(t *testing.T) {
	var jsonBuf bytes.Buffer
	jsonLog := NewLogger(LoggerOptions{Format: "json", Output: &jsonBuf})
	jsonLog.Info("server started", "port", 8080)
	var decoded map[string]any
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("expected valid JSON log line, got %q: %v", jsonBuf.String(), err)
	}
	if decoded["msg"] != "server started" {
		t.Fatalf("unexpected msg: %v", decoded["msg"])
	}

	var textBuf bytes.Buffer
	textLog := NewLogger(LoggerOptions{Format: "text", Output: &textBuf})
	textLog.Info("local started", "port", 5602)
	if !strings.Contains(textBuf.String(), "local started") {
		t.Fatalf("unexpected text log: %q", textBuf.String())
	}
	if strings.Contains(textBuf.String(), "\x1b[") {
		t.Fatalf("non-TTY auto text log should not emit ANSI codes: %q", textBuf.String())
	}
}

func TestColoredLoggerAndToggle(t *testing.T) {
	origDefault := DefaultLogColor
	t.Cleanup(func() { DefaultLogColor = origDefault })

	for _, valid := range []string{"", "auto", "always", "never", "true", "false", "on", "off", "ALWAYS"} {
		if !ValidColorMode(valid) {
			t.Errorf("expected ValidColorMode(%q) = true", valid)
		}
	}
	if ValidColorMode("rainbow") {
		t.Error("expected ValidColorMode(\"rainbow\") = false")
	}

	var buf bytes.Buffer
	if !ResolveColor("always", &buf) {
		t.Fatal("expected ResolveColor(always) = true")
	}
	if ResolveColor("never", &buf) {
		t.Fatal("expected ResolveColor(never) = false")
	}

	// Env override TOKENHUB_LOG_COLOR works when mode is empty.
	t.Setenv("TOKENHUB_LOG_COLOR", "always")
	if !ResolveColor("", &buf) {
		t.Fatal("expected TOKENHUB_LOG_COLOR=always to enable color")
	}
	t.Setenv("TOKENHUB_LOG_COLOR", "never")
	if ResolveColor("", &buf) {
		t.Fatal("expected TOKENHUB_LOG_COLOR=never to disable color")
	}
	t.Setenv("TOKENHUB_LOG_COLOR", "")

	// Production default disables auto color even if output were a TTY.
	DefaultLogColor = "false"
	if ResolveColor("auto", &buf) {
		t.Fatal("expected DefaultLogColor=false to disable auto color")
	}

	// Colored console output + plain FileOutput isolation.
	var consoleBuf, fileBuf bytes.Buffer
	log := NewLogger(LoggerOptions{
		Format:     "text",
		Color:      "always",
		Level:      slog.LevelDebug,
		Output:     &consoleBuf,
		FileOutput: &fileBuf,
	}).With("service", "tokenhub").WithGroup("http")
	log.Debug("debug event")
	log.Info("server ready", "addr", "127.0.0.1:8080")
	log.Warn("slow upstream", "latency_ms", 420)
	log.Error("request failed", "err", "connection refused")

	consoleOut := consoleBuf.String()
	fileOut := fileBuf.String()
	if !strings.Contains(consoleOut, "\x1b[") {
		t.Fatalf("expected ANSI escape codes in colored console output:\n%s", consoleOut)
	}
	for _, want := range []string{"DEBUG", "INFO", "WARN", "ERROR", "service", "http.addr", "127.0.0.1:8080", "http.err", `"connection refused"`} {
		if !strings.Contains(consoleOut, want) {
			t.Errorf("colored console output missing %q:\n%s", want, consoleOut)
		}
	}
	if strings.Contains(fileOut, "\x1b[") {
		t.Fatalf("FileOutput must never contain ANSI escape codes:\n%s", fileOut)
	}
	if !strings.Contains(fileOut, "server ready") || !strings.Contains(fileOut, "http.addr=127.0.0.1:8080") {
		t.Fatalf("unexpected FileOutput content:\n%s", fileOut)
	}

	// JSON format must stay valid ANSI-free JSON even when Color is "always".
	var jsonBuf bytes.Buffer
	jsonLog := NewLogger(LoggerOptions{Format: "json", Color: "always", Output: &jsonBuf})
	jsonLog.Info("json line", "ok", true)
	if strings.Contains(jsonBuf.String(), "\x1b[") {
		t.Fatalf("JSON output must not contain ANSI escapes: %q", jsonBuf.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(jsonBuf.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid JSON output: %v (%q)", err, jsonBuf.String())
	}
}
