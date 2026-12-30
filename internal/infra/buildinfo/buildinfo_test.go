package buildinfo

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestBannerFormattingAndBuildInfo(t *testing.T) {
	info := BuildInfo{
		Version:   "v0.2.0",
		Commit:    "abc1234",
		BuildTime: "2026-12-30T15:00:00Z",
		GoVersion: "go1.27.1",
		Platform:  "darwin/arm64",
	}
	plain := FormatBanner(BannerOptions{
		Edition: "Server Gateway",
		Mode:    "prod",
		Build:   info,
		Fields: []BannerField{
			{Label: "Gateway", Value: "http://127.0.0.1:8080"},
			{Label: "Empty", Value: "   "},
		},
		Color: false,
	})
	if strings.Contains(plain, "\x1b[") {
		t.Fatalf("expected no ANSI escapes in plain banner:\n%s", plain)
	}
	for _, want := range []string{
		"TokenHub · Server Gateway (prod)",
		"v0.2.0 (abc1234) · go1.27.1 · darwin/arm64",
		"2026-12-30T15:00:00Z",
		"http://127.0.0.1:8080",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("plain banner missing %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "Empty") {
		t.Errorf("blank field should be omitted:\n%s", plain)
	}

	colored := FormatBanner(BannerOptions{
		Edition: "Local Observer",
		Mode:    "dev",
		Build:   info,
		Fields:  []BannerField{{Label: "Proxy", Value: "http://127.0.0.1:5601"}},
		Color:   true,
	})
	if !strings.Contains(colored, "\x1b[") {
		t.Fatalf("expected ANSI escapes in colored banner:\n%s", colored)
	}

	var buf bytes.Buffer
	PrintBanner(&buf, BannerOptions{Edition: "Local Observer", Mode: "dev", Build: info})
	if buf.Len() == 0 || strings.Contains(buf.String(), "\x1b[") {
		t.Fatalf("PrintBanner to non-TTY buffer should render plain banner, got:\n%s", buf.String())
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	if got := ShortenHome(filepath.Join(home, ".tokenhub-dev", "config.toml")); got != filepath.Join("~", ".tokenhub-dev", "config.toml") {
		t.Fatalf("ShortenHome() = %q", got)
	}
}
