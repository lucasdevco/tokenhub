// Package buildinfo provides link-time version/commit/build metadata, path
// formatting helpers, and the startup CLI banner shared across binaries.
package buildinfo

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/lucasdevco/tokenhub/internal/infra/logging"
)

// Build metadata optionally injected at link time via:
//
//	-ldflags "-X github.com/lucasdevco/tokenhub/internal/infra/buildinfo.Version=..."
var (
	Version   = "dev"
	Commit    = ""
	BuildTime = ""
)

// BuildInfo describes the binary version, VCS commit, build timestamp, and target runtime.
type BuildInfo struct {
	Version   string
	Commit    string
	BuildTime string
	GoVersion string
	Platform  string
}

// CurrentBuildInfo returns build metadata from ldflags with runtime/debug.ReadBuildInfo fallback.
func CurrentBuildInfo() BuildInfo {
	info := BuildInfo{
		Version:   strings.TrimSpace(Version),
		Commit:    strings.TrimSpace(Commit),
		BuildTime: strings.TrimSpace(BuildTime),
		GoVersion: runtime.Version(),
		Platform:  runtime.GOOS + "/" + runtime.GOARCH,
	}

	if bi, ok := debug.ReadBuildInfo(); ok {
		if (info.Version == "" || info.Version == "dev") && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			info.Version = bi.Main.Version
		}
		var vcsRev, vcsTime string
		var vcsModified bool
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				vcsRev = s.Value
			case "vcs.time":
				vcsTime = s.Value
			case "vcs.modified":
				vcsModified = s.Value == "true"
			}
		}
		if info.Commit == "" && vcsRev != "" {
			if len(vcsRev) > 7 {
				vcsRev = vcsRev[:7]
			}
			if vcsModified {
				vcsRev += "-dirty"
			}
			info.Commit = vcsRev
		}
		if info.BuildTime == "" && vcsTime != "" {
			info.BuildTime = vcsTime
		}
	}

	if info.Version == "" {
		info.Version = "dev"
	}
	if info.Commit == "" {
		info.Commit = "unknown"
	}
	if info.BuildTime == "" {
		info.BuildTime = "local"
	}
	return info
}

// Summary formats version, commit, Go toolchain, and platform in a single compact line.
func (b BuildInfo) Summary() string {
	return fmt.Sprintf("%s (%s) · %s · %s", b.Version, b.Commit, b.GoVersion, b.Platform)
}

// BannerField is a single key-value row displayed in the startup banner.
type BannerField struct {
	Label string
	Value string
}

// BannerOptions configures startup banner rendering.
type BannerOptions struct {
	Edition   string
	Mode      string
	Build     BuildInfo
	Fields    []BannerField
	Color     bool
	ColorMode string
}

const asciiLogo = `  _____     _              _   _       _
 |_   _|__ | | _____ _ __ | | | |_   _| |__
   | |/ _ \| |/ / _ \ '_ \| |_| | | | | '_ \
   | | (_) |   <  __/ | | |  _  | |_| | |_) |
   |_|\___/|_|\_\___|_| |_|_| |_|\__,_|_.__/`

const (
	ansiReset     = "\x1b[0m"
	ansiBoldCyan  = "\x1b[1;36m"
	ansiBoldWhite = "\x1b[1;37m"
	ansiDim       = "\x1b[2m"
	ansiGreen     = "\x1b[32m"
)

// FormatBanner renders the ASCII wordmark, build metadata, and runtime fields.
func FormatBanner(opts BannerOptions) string {
	build := opts.Build
	if build.Version == "" && build.GoVersion == "" {
		build = CurrentBuildInfo()
	}

	style := func(code, text string) string {
		if !opts.Color || code == "" {
			return text
		}
		return code + text + ansiReset
	}

	var sb strings.Builder
	sb.WriteByte('\n')
	sb.WriteString(style(ansiBoldCyan, asciiLogo))
	sb.WriteString("\n\n")

	title := "TokenHub"
	if opts.Edition != "" {
		title += " · " + opts.Edition
	}
	if opts.Mode != "" {
		title += " (" + opts.Mode + ")"
	}
	sb.WriteString("  ")
	sb.WriteString(style(ansiBoldWhite, title))
	sb.WriteByte('\n')
	sb.WriteString("  ")
	sb.WriteString(style(ansiDim, "────────────────────────────────────────────────────"))
	sb.WriteByte('\n')

	rows := make([]BannerField, 0, len(opts.Fields)+2)
	rows = append(rows,
		BannerField{Label: "Build", Value: build.Summary()},
		BannerField{Label: "Built", Value: build.BuildTime},
	)
	for _, f := range opts.Fields {
		if strings.TrimSpace(f.Value) != "" {
			rows = append(rows, f)
		}
	}

	for _, row := range rows {
		label := fmt.Sprintf("%-10s", row.Label)
		valColor := ""
		if strings.HasPrefix(row.Value, "http://") || strings.HasPrefix(row.Value, "https://") {
			valColor = ansiGreen
		}
		sb.WriteString("  ")
		sb.WriteString(style(ansiDim, label))
		sb.WriteByte(' ')
		sb.WriteString(style(valColor, row.Value))
		sb.WriteByte('\n')
	}
	sb.WriteByte('\n')
	return sb.String()
}

// PrintBanner writes the startup banner to w, resolving ANSI colors from
// ColorMode (or logging.DefaultLogColor + TTY detection in "auto" mode).
func PrintBanner(w io.Writer, opts BannerOptions) {
	if w == nil {
		return
	}
	if !opts.Color {
		opts.Color = logging.ResolveColor(opts.ColorMode, w)
	}
	_, _ = io.WriteString(w, FormatBanner(opts))
}

// ShortenHome replaces a leading $HOME prefix with "~" for concise display.
func ShortenHome(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return path
	}
	cleanHome := filepath.Clean(home)
	cleanPath := filepath.Clean(path)
	if cleanPath == cleanHome {
		return "~"
	}
	prefix := cleanHome + string(filepath.Separator)
	if strings.HasPrefix(cleanPath, prefix) {
		return "~" + string(filepath.Separator) + strings.TrimPrefix(cleanPath, prefix)
	}
	return path
}
