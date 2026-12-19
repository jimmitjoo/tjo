package tjo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/config"
)

func TestReadmeEnvExampleMatchesConfigLoad(t *testing.T) {
	body, err := os.ReadFile("readme.md")
	if err != nil {
		t.Fatalf("read readme.md: %v", err)
	}

	env := parseReadmeEnvBlock(t, string(body))
	if len(env) == 0 {
		t.Fatal("readme.md contains no keys in its ```env block")
	}

	readKeys := make(map[string]bool)
	cfg, err := config.LoadFrom(func(key string) (string, bool) {
		readKeys[key] = true
		v, ok := env[key]
		return v, ok
	})
	if err != nil {
		t.Fatalf("config.LoadFrom failed on readme.md .env example: %v", err)
	}

	for key := range env {
		if !readKeys[key] {
			t.Errorf("readme.md .env example sets %q, which config.Load does not read", key)
		}
	}

	if host, ok := env["REDIS_HOST"]; ok && strings.Contains(host, ":") {
		t.Errorf("readme.md REDIS_HOST=%q includes a port; tjo dials Host:Port with REDIS_PORT (default 6379)", host)
	}
	if strings.Contains(cfg.Redis.Host, ":") {
		t.Errorf("parsed cfg.Redis.Host=%q includes a port", cfg.Redis.Host)
	}
}

func TestReadmeMCPToolsMatchServer(t *testing.T) {
	readme, err := os.ReadFile("readme.md")
	if err != nil {
		t.Fatalf("read readme.md: %v", err)
	}
	mcpSrc, err := os.ReadFile(filepath.Join("cmd", "tjo", "mcp.go"))
	if err != nil {
		t.Fatalf("read cmd/tjo/mcp.go: %v", err)
	}

	toolNameRe := regexp.MustCompile(`Name:\s*"(tjo_[a-z0-9_]+)"`)
	matches := toolNameRe.FindAllStringSubmatch(string(mcpSrc), -1)
	if len(matches) == 0 {
		t.Fatal("found no MCP tools in cmd/tjo/mcp.go")
	}
	for _, m := range matches {
		tool := m[1]
		if !strings.Contains(string(readme), "`"+tool+"`") {
			t.Errorf("readme.md MCP table is missing tool %q registered in cmd/tjo/mcp.go", tool)
		}
	}
}

func TestReadmeRelativeLinksExist(t *testing.T) {
	body, err := os.ReadFile("readme.md")
	if err != nil {
		t.Fatalf("read readme.md: %v", err)
	}
	linkRe := regexp.MustCompile(`\]\(([^)]+)\)`)
	inFence := false
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		for _, m := range linkRe.FindAllStringSubmatch(line, -1) {
			target := m[1]
			if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "#") {
				continue
			}
			pathOnly, _, _ := strings.Cut(target, "#")
			if pathOnly == "" {
				continue
			}
			if _, err := os.Stat(pathOnly); err != nil {
				t.Errorf("readme.md link %q does not exist: %v", target, err)
			}
		}
	}
}

func parseReadmeEnvBlock(t *testing.T, body string) map[string]string {
	t.Helper()
	const fence = "```env"
	start := strings.Index(body, fence)
	if start < 0 {
		t.Fatal("readme.md has no ```env fenced block")
	}
	rest := body[start+len(fence):]
	end := strings.Index(rest, "```")
	if end < 0 {
		t.Fatal("readme.md ```env block is not closed")
	}

	env := make(map[string]string)
	for _, line := range strings.Split(rest[:end], "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("malformed line in readme.md ```env block: %q", line)
		}
		env[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return env
}
