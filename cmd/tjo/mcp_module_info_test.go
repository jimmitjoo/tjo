package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/core"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func connectMCPClient(t *testing.T) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	srv := mcp.NewServer(&mcp.Implementation{Name: "tjo", Version: "test"}, nil)
	registerTools(srv)

	ss, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func callMCPToolText(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool(%q): %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

type moduleSections struct {
	imports []string
	newArgs []string
	routes  []string
	usage   []string
}

// parseModuleInfoSections extracts the 2-space indented Go snippets from a
// getModuleInfo reply by section header so every Go snippet handed to agents
// is type-checked against the real framework packages.
func parseModuleInfoSections(info string) moduleSections {
	var (
		out     moduleSections
		current string
		buf     []string
	)
	flush := func() {
		if len(buf) == 0 {
			return
		}
		block := strings.TrimSpace(strings.Join(buf, "\n"))
		buf = nil
		if block == "" {
			return
		}
		switch current {
		case "imports":
			for _, l := range strings.Split(block, "\n") {
				l = strings.TrimSpace(l)
				if strings.HasPrefix(l, `"`) && strings.HasSuffix(l, `"`) {
					out.imports = append(out.imports, l)
				}
			}
		case "new":
			out.newArgs = append(out.newArgs, block)
		case "routes":
			out.routes = append(out.routes, block)
		case "usage":
			out.usage = append(out.usage, block)
		}
	}

	for _, line := range strings.Split(info, "\n") {
		if strings.HasPrefix(line, "  ") {
			buf = append(buf, strings.TrimPrefix(line, "  "))
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if len(buf) > 0 {
				buf = append(buf, "")
			}
			continue
		}
		flush()
		lower := strings.ToLower(trimmed)
		switch {
		case strings.Contains(lower, "imports:"):
			current = "imports"
		case strings.Contains(lower, "tjo.withmodules("):
			current = "new"
		case strings.Contains(lower, "routes.go"):
			current = "routes"
		case strings.HasPrefix(lower, "usage"):
			current = "usage"
		default:
			current = ""
		}
	}
	flush()
	return out
}

// Regression (#319): tjo_module_info must cover every module listed in
// skeleton/bootstrap.go.txt plus websocket, point agents at bootstrap.go
// (not main.go), recommend app.SendMail + views/mail/ for email, and emit Go
// snippets that actually compile against the live framework packages.
func TestMCPModuleInfoCoversAllBootstrapModulesAndCompiles(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go toolchain")
	}

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	cs := connectMCPClient(t)

	allModules := []string{
		"sms",
		"email",
		"websocket",
		"otel",
		"badgercache",
		"s3filesystem",
		"miniofilesystem",
	}

	importSet := map[string]bool{
		`"context"`:                  true,
		`"net/http"`:                 true,
		`"github.com/jimmitjoo/tjo"`: true,
	}
	var fnBodies strings.Builder

	for _, mod := range allModules {
		text, isErr := callMCPToolText(t, cs, "tjo_module_info", map[string]any{"module": mod})
		if isErr || strings.TrimSpace(text) == "" {
			t.Errorf("tjo_module_info(%q) returned error/empty: isErr=%v text=%q", mod, isErr, text)
			continue
		}
		if strings.Contains(text, "main.go") {
			t.Errorf("tjo_module_info(%q) still points at main.go instead of bootstrap.go:\n%s", mod, text)
		}
		if !strings.Contains(text, "bootstrap.go") {
			t.Errorf("tjo_module_info(%q) should tell agents to register the module in bootstrap.go:\n%s", mod, text)
		}
		if mod == "email" {
			if !strings.Contains(text, "app.SendMail") || !strings.Contains(text, "views/mail/") {
				t.Errorf("tjo_module_info(\"email\") must recommend app.SendMail and views/mail/ templates:\n%s", text)
			}
			if strings.Contains(text, "app.Background.Mail.Send") {
				t.Errorf("tjo_module_info(\"email\") should not recommend app.Background.Mail.Send with Template for generated apps:\n%s", text)
			}
		}

		sec := parseModuleInfoSections(text)
		for _, imp := range sec.imports {
			importSet[imp] = true
		}

		fmt.Fprintf(&fnBodies, "func checkModule_%s(ctx context.Context, app *tjo.Tjo, rootPath string, r *http.Request, ws tjo.Module, localPath string) error {\n", mod)
		fmt.Fprintf(&fnBodies, "\t_, _, _, _, _, _ = ctx, app, rootPath, r, ws, localPath\n")
		for _, arg := range sec.newArgs {
			fmt.Fprintf(&fnBodies, "\t_, _ = tjo.New(rootPath, tjo.WithModules(\n%s,\n\t))\n", arg)
		}
		for _, routeSnippet := range sec.routes {
			fmt.Fprintf(&fnBodies, "\t{\n%s\n\t}\n", routeSnippet)
		}
		for _, usageSnippet := range sec.usage {
			fmt.Fprintf(&fnBodies, "\t{\n%s\n", usageSnippet)
			if strings.HasPrefix(strings.TrimSpace(usageSnippet), "err :=") {
				fmt.Fprintf(&fnBodies, "\t\t_ = err\n")
			}
			fmt.Fprintf(&fnBodies, "\t}\n")
		}
		fmt.Fprintf(&fnBodies, "\treturn nil\n}\n\n")
	}

	var src strings.Builder
	src.WriteString("package mcpcheck\n\nimport (\n")
	for imp := range importSet {
		src.WriteString("\t" + imp + "\n")
	}
	src.WriteString(")\n\n")
	src.WriteString(fnBodies.String())

	tmp := t.TempDir()
	localCheck := filepath.Join(tmp, "check.go")
	if err := os.WriteFile(localCheck, []byte(src.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	overlayFile := filepath.Join(tmp, "overlay.json")
	payload, err := json.Marshal(struct {
		Replace map[string]string
	}{
		Replace: map[string]string{
			filepath.Join(repoRoot, "cmd", "tjo", "mcpcheck", "check.go"): localCheck,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlayFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	// Also verify every module documented in skeleton/bootstrap.go.txt is
	// known to tjo_module_info so future modules cannot drift out of sync.
	bootstrapRaw, err := os.ReadFile(filepath.Join("skeleton", "bootstrap.go.txt"))
	if err != nil {
		t.Fatal(err)
	}
	bootModRe := regexp.MustCompile(`(\w+)\.NewModule\(\)`)
	seenBoot := map[string]bool{}
	for _, m := range bootModRe.FindAllStringSubmatch(string(bootstrapRaw), -1) {
		seenBoot[m[1]] = true
	}
	for mod := range seenBoot {
		text, isErr := callMCPToolText(t, cs, "tjo_module_info", map[string]any{"module": mod})
		if isErr || strings.TrimSpace(text) == "" {
			t.Errorf("module %q from skeleton/bootstrap.go.txt is unknown to tjo_module_info: %q", mod, text)
		}
	}

	unknownText, unknownErr := callMCPToolText(t, cs, "tjo_module_info", map[string]any{"module": "nonexistent"})
	if !unknownErr {
		t.Errorf("expected IsError for unknown module, got %q", unknownText)
	}
	for _, mod := range allModules {
		if !strings.Contains(unknownText, mod) {
			t.Errorf("unknown module error %q omits available module %q", unknownText, mod)
		}
	}

	cmd := exec.Command(gobin, "build", "-overlay", overlayFile, "./cmd/tjo/mcpcheck")
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Go snippets from tjo_module_info failed to compile:\n%s\n\nGenerated source:\n%s", out, src.String())
	}
}

// Regression (#319): tjo_create_mail must report the actual views/mail/*.html
// and .txt files written by doMail, not nonexistent .html.tmpl/.plain.tmpl files.
func TestMCPCreateMailReplyMatchesCreatedFiles(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	origCfg := cfg
	cfg = &core.CLIConfig{RootPath: dir}
	t.Cleanup(func() { cfg = origCfg })

	cs := connectMCPClient(t)
	reply, isErr := callMCPToolText(t, cs, "tjo_create_mail", map[string]any{"name": "welcome"})
	if isErr {
		t.Fatalf("tjo_create_mail returned error: %s", reply)
	}

	if strings.Contains(reply, ".html.tmpl") || strings.Contains(reply, ".plain.tmpl") {
		t.Errorf("tjo_create_mail reply still names nonexistent .tmpl files: %q", reply)
	}

	for _, rel := range []string{"views/mail/welcome.html", "views/mail/welcome.txt", "views/mail/layout.html"} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			t.Errorf("expected doMail to create %s: %v", rel, err)
		}
		if !strings.Contains(reply, rel) {
			t.Errorf("tjo_create_mail reply %q does not name created file %q", reply, rel)
		}
	}
}

// Regression (#319): tjo_setup_docker must name every file doDocker writes
// (including Dockerfile.dev, docker-compose.dev.yml and .air.toml), and every
// file named must actually exist on disk.
func TestMCPSetupDockerReplyMatchesCreatedFiles(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	origCfg := cfg
	cfg = &core.CLIConfig{RootPath: dir, AppName: "demo"}
	t.Cleanup(func() { cfg = origCfg })

	cs := connectMCPClient(t)
	reply, isErr := callMCPToolText(t, cs, "tjo_setup_docker", map[string]any{})
	if isErr {
		t.Fatalf("tjo_setup_docker returned error: %s", reply)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("tjo_setup_docker created no files")
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.Contains(reply, name) {
			t.Errorf("tjo_setup_docker created %q but reply omits it: %q", name, reply)
		}
	}
	for _, name := range dockerFileNames() {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("tjo_setup_docker reply names %q but file does not exist: %v", name, err)
		}
		if !strings.Contains(reply, name) {
			t.Errorf("tjo_setup_docker reply omits %q: %q", name, reply)
		}
	}
}

// Regression (#319): tjo_setup_auth reply must list every route written from
// templates/{auth,2fa,social}.routes.txt (including /activate-account,
// /user/2fa/setup|verify-setup|disable, and social login routes).
func TestMCPSetupAuthReplyListsAllAuthRoutes(t *testing.T) {
	work := t.TempDir()
	appDir := filepath.Join(work, "authreplydemo")
	if err := extractSkeleton(appDir); err != nil {
		t.Fatalf("extractSkeleton: %v", err)
	}

	envTpl, err := templateFS.ReadFile("templates/env.txt")
	if err != nil {
		t.Fatal(err)
	}
	envContent := strings.ReplaceAll(string(envTpl), "${APP_NAME}", "authreplydemo")
	envContent = strings.ReplaceAll(envContent, "${KEY}", "0123456789abcdef0123456789abcdef")
	envContent = strings.ReplaceAll(envContent, "DATABASE_TYPE=", "DATABASE_TYPE=sqlite")
	envContent = strings.ReplaceAll(envContent, "DATABASE_NAME=", "DATABASE_NAME=authreplydemo")
	if err := os.WriteFile(filepath.Join(appDir, ".env"), []byte(envContent), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DATABASE_TYPE", "sqlite")
	origAppURL := appUrl
	appUrl = "authreplydemo"
	t.Cleanup(func() { appUrl = origAppURL })

	origCfg := cfg
	cfg = &core.CLIConfig{
		RootPath: appDir,
		DBType:   "sqlite",
		Config: &config.Config{
			Database: config.DatabaseConfig{Type: "sqlite", Name: "authreplydemo"},
		},
	}
	t.Cleanup(func() { cfg = origCfg })

	t.Chdir(appDir)
	updateSource()

	cs := connectMCPClient(t)
	reply, isErr := callMCPToolText(t, cs, "tjo_setup_auth", map[string]any{})
	if isErr {
		t.Fatalf("tjo_setup_auth returned error: %s", reply)
	}

	routeRe := regexp.MustCompile(`\.(?:Get|Post|Put|Patch|Delete)\("([^"]+)"`)
	for _, tpl := range []string{
		"templates/auth.routes.txt",
		"templates/2fa.routes.txt",
		"templates/social.routes.txt",
	} {
		raw, err := templateFS.ReadFile(tpl)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range routeRe.FindAllStringSubmatch(string(raw), -1) {
			pattern := m[1]
			if !strings.Contains(reply, pattern) {
				t.Errorf("tjo_setup_auth reply omits route %q from %s:\n%s", pattern, tpl, reply)
			}
		}
	}
}
