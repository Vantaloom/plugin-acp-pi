package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"vantaloom.dev/plugins/acp-pi/bridge"
	acphostv1 "vantaloom.dev/proto/gen/vantaloom/plugins/acp_host/v1"
	"vantaloom.dev/sdk/go/acp/adapterkit"
)

const sampleRelease = `{"tag_name":"v1.10.0","assets":[
 {"name":"pi-windows-x64.zip","browser_download_url":"https://example.test/pi-windows-x64.zip","digest":"sha256:EBFB395DF6253AEBF410F1EFB27C8BC763D126B525F6A6B0ADEF6B952E5761CB"},
 {"name":"pi-linux-arm64.tar.gz","browser_download_url":"https://example.test/pi-linux-arm64.tar.gz","digest":"sha256:8a481b3a167f8442813e2263b1f6025a99480ac39b1d02f841b4627a8b2aaaba"},
 {"name":"pi-darwin-x64.tar.gz","browser_download_url":"https://example.test/pi-darwin-x64.tar.gz","digest":""}
]}`

func TestDownloadPicksThePlatformArchiveWithItsDigest(t *testing.T) {
	for _, tc := range []struct{ goos, goarch, asset, bin, archive string }{
		{"windows", "amd64", "pi-windows-x64.zip", "pi.exe", "zip"},
		{"windows", "arm64", "pi-windows-arm64.zip", "pi.exe", "zip"},
		{"linux", "arm64", "pi-linux-arm64.tar.gz", "pi/pi", "tar.gz"},
		{"darwin", "arm64", "pi-darwin-arm64.tar.gz", "pi/pi", "tar.gz"},
	} {
		asset, bin, archive := piReleaseAsset(tc.goos, tc.goarch)
		if asset != tc.asset || bin != tc.bin || archive != tc.archive {
			t.Fatalf("%s/%s: %s %s %s", tc.goos, tc.goarch, asset, bin, archive)
		}
	}
	if asset, _, _ := piReleaseAsset("freebsd", "amd64"); asset != "" {
		t.Fatal("an unsupported platform got an archive")
	}
	var rel adapterkit.GitHubRelease
	if err := json.Unmarshal([]byte(sampleRelease), &rel); err != nil {
		t.Fatal(err)
	}
	official := adapterkit.ResolvedQuery{DownloadQuery: adapterkit.DownloadQuery{Source: adapterkit.SourceGitHub}}
	res, err := piDownloadFromRelease(&rel, official, "pi-windows-x64.zip", "pi.exe", "zip")
	if err != nil || res.GetVersion() != "1.10.0" || res.GetExpectedSha256() != "ebfb395df6253aebf410f1efb27c8bc763d126b525f6a6b0adef6b952e5761cb" ||
		res.GetDownloadUrl() != "https://example.test/pi-windows-x64.zip" || res.GetBinarySubpath() != "pi.exe" {
		t.Fatalf("windows: %+v %v", res, err)
	}
	if _, err := piDownloadFromRelease(&rel, official, "pi-darwin-x64.tar.gz", "pi/pi", "tar.gz"); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("an archive without a digest must not be offered: %v", err)
	}
	if _, err := piDownloadFromRelease(&rel, official, "pi-linux-x64.tar.gz", "pi/pi", "tar.gz"); err == nil {
		t.Fatal("a missing asset must fail")
	}
	mirror := adapterkit.ResolvedQuery{DownloadQuery: adapterkit.DownloadQuery{Source: adapterkit.SourceGitHubMirror, MirrorPrefix: "https://gh.example/"}}
	res, err = piDownloadFromRelease(&rel, mirror, "pi-windows-x64.zip", "pi.exe", "zip")
	if err != nil || res.GetDownloadUrl() != "https://gh.example/https://example.test/pi-windows-x64.zip" || res.GetExpectedSha256() == "" {
		t.Fatalf("mirror: %+v %v", res, err)
	}
}

func piQuery(version string) adapterkit.ResolvedQuery {
	return adapterkit.ResolvedQuery{DownloadQuery: adapterkit.DownloadQuery{Goos: "linux", Goarch: "arm64", Source: adapterkit.SourceGitHub, Version: version}}
}

func TestDownloadLooksUpTheReleaseThroughTheClient(t *testing.T) {
	var paths []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/earendil-works/pi/releases/latest":
			http.Redirect(w, r, srv.URL+"/earendil-works/pi/releases/tag/v1.10.0", http.StatusFound)
		case "/earendil-works/pi/releases/expanded_assets/v1.10.0":
			_, _ = w.Write([]byte(`<ul>
<li><a href="/earendil-works/pi/releases/download/v1.10.0/pi-windows-x64.zip">pi-windows-x64.zip</a><span>sha256:EBFB395DF6253AEBF410F1EFB27C8BC763D126B525F6A6B0ADEF6B952E5761CB</span></li>
<li><a href="/earendil-works/pi/releases/download/v1.10.0/pi-linux-arm64.tar.gz">pi-linux-arm64.tar.gz</a><span>sha256:8a481b3a167f8442813e2263b1f6025a99480ac39b1d02f841b4627a8b2aaaba</span></li>
</ul>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := adapterkit.GitHubWebBase
	adapterkit.GitHubWebBase = srv.URL
	defer func() { adapterkit.GitHubWebBase = old }()
	res, err := resolvePiDownload(context.Background(), piQuery(""), srv.Client())
	if err != nil || res.GetDownloadUrl() == "" || !slices.Contains(paths, "/earendil-works/pi/releases/latest") || !slices.Contains(paths, "/earendil-works/pi/releases/expanded_assets/v1.10.0") {
		t.Fatalf("%+v %v (paths %v)", res, err, paths)
	}
	paths = nil
	if _, err := resolvePiDownload(context.Background(), piQuery("1.10.0"), srv.Client()); err != nil || len(paths) != 1 || paths[0] != "/earendil-works/pi/releases/expanded_assets/v1.10.0" {
		t.Fatalf("pinned: %v (paths %v)", err, paths)
	}
	if _, err := resolvePiDownload(context.Background(), piQuery("9.9.9"), srv.Client()); err == nil || !strings.Contains(err.Error(), "9.9.9") {
		t.Fatalf("a missing version must be named: %v", err)
	}
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		http.Error(w, "rate limited", http.StatusForbidden)
	}))
	defer failing.Close()
	adapterkit.GitHubWebBase = failing.URL
	if _, err := resolvePiDownload(context.Background(), piQuery(""), failing.Client()); err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("a failed lookup must say why: %v", err)
	}
}

func init() {
	piVersionOf = func(context.Context, string, []string) (string, error) { return bridge.MinPiVersion, nil }
}

func launchReq(t *testing.T, track acphostv1.AgentTrackMode) *acphostv1.PrepareLaunchRequest {
	return &acphostv1.PrepareLaunchRequest{
		RuntimeDataDir:               t.TempDir(),
		TrackMode:                    track,
		ModelId:                      "ch1::big",
		Effort:                       "high",
		GatewayBaseUrl:               "http://127.0.0.1:8790/v3/llm-proxy",
		ConversationModelsRestricted: true,
		ConversationModelIds:         []string{"ch1::big", "ch1::small"},
		ConversationModels: []*acphostv1.SubagentModelInfo{
			{Id: "ch1::big", Label: "Big · 渠道", Efforts: []string{"low", "medium", "high", "xhigh"}, ContextWindow: 200000, SupportsVision: true, MaxOutputTokens: 32000},
			{Id: "ch1::small", Label: "Small", ContextWindow: 0},
		},
		PriorRounds: []*acphostv1.CanonicalRound{{RoundId: "r", Items: []*acphostv1.CanonicalTurnItem{{Kind: "user", Text: "hi"}}}},
	}
}

func draftFor() *adapterkit.LaunchDraft {
	return &adapterkit.LaunchDraft{ExecutablePath: "/opt/pi/pi", ResolvedUnderlyingBin: "/opt/pi/pi", SessionNewMeta: map[string]any{}}
}

func envMap(env []string) map[string]string {
	out := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}

func TestGatewayLaunchPlan(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	req := launchReq(t, acphostv1.AgentTrackMode_AGENT_TRACK_MODE_CUSTOM_GATEWAY)
	d := draftFor()
	d.EffectiveTrackMode = req.GetTrackMode()
	if err := customizePiLaunch(context.Background(), req, d); err != nil {
		t.Fatal(err)
	}
	env := envMap(d.Env)
	agentDir := env[bridge.EnvAgentDir]
	if agentDir == "" || !strings.HasPrefix(agentDir, req.GetRuntimeDataDir()) || !slices.Contains(d.EphemeralCleanupPaths, agentDir) {
		t.Fatalf("config folder %q (cleanup %v)", agentDir, d.EphemeralCleanupPaths)
	}
	if env[bridge.EnvVersion] != bridge.MinPiVersion {
		t.Fatalf("the adapter's probed version is handed to the bridge: %q", env[bridge.EnvVersion])
	}
	if env[bridge.EnvProvider] != gatewayProvider || env[bridge.EnvTrack] != "gateway" || env[envAPIKey] != "vantaloom-local" || env[bridge.EnvRelayRounds] == "" {
		t.Fatalf("env %v", env)
	}
	if d.Args[0] != flagBridgePiRPC || d.Args[1] != "/opt/pi/pi" {
		t.Fatalf("args %v", d.Args)
	}
	// pi's own file tools replace Vantaloom's; Vantaloom's command tools stay for background commands (pi's bash is
	// foreground only).
	if slices.Contains(d.MountOmitTools, "vantaloom_exec") || slices.Contains(d.MountOmitTools, "vantaloom_process_kill") ||
		!slices.Contains(d.MountOmitTools, "vantaloom_grep") || d.CrossAgentToolsOnly {
		t.Fatalf("mount: omit %v cross %v", d.MountOmitTools, d.CrossAgentToolsOnly)
	}
	if !d.ConversationModelsBaked || d.RestartOnModelChange || d.SessionNewMeta["modelId"] != "ch1::big" || d.SessionNewMeta["effort"] != "high" {
		t.Fatalf("models baked %v restart %v meta %v", d.ConversationModelsBaked, d.RestartOnModelChange, d.SessionNewMeta)
	}
	raw, err := os.ReadFile(filepath.Join(agentDir, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Providers map[string]struct {
			BaseURL string    `json:"baseUrl"`
			APIKey  string    `json:"apiKey"`
			Models  []piModel `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	p := doc.Providers[gatewayProvider]
	if p.BaseURL != "http://127.0.0.1:8790/v3/llm-proxy/v1" || p.APIKey != "$"+envAPIKey || len(p.Models) != 2 {
		t.Fatalf("provider %+v", p)
	}
	big := p.Models[0]
	if big.ContextWindow != 200000 || big.MaxTokens != 32000 || !slices.Contains(big.Input, "image") || !big.Reasoning {
		t.Fatalf("big %+v", big)
	}
	if big.ThinkingLevelMap["minimal"] != nil || *big.ThinkingLevelMap["high"] != "high" || *big.ThinkingLevelMap["xhigh"] != "xhigh" {
		t.Fatalf("levels %+v", big.ThinkingLevelMap)
	}
	if _, offered := big.ThinkingLevelMap["max"]; offered {
		t.Fatal("max is opt-in and the model lacks it")
	}
	if small := p.Models[1]; small.Reasoning || small.ContextWindow != 0 || slices.Contains(small.Input, "image") {
		t.Fatalf("small %+v", small)
	}
	if !strings.Contains(string(mustRead(t, filepath.Join(agentDir, "settings.json"))), `"quietStartup": true`) {
		t.Fatal("settings.json lacks quietStartup")
	}
}

func TestStripAndDirectLaunchPlans(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	req := launchReq(t, acphostv1.AgentTrackMode_AGENT_TRACK_MODE_CUSTOM_GATEWAY)
	req.StripNativeTools = true
	d := draftFor()
	d.EffectiveTrackMode = req.GetTrackMode()
	if err := customizePiLaunch(context.Background(), req, d); err != nil {
		t.Fatal(err)
	}
	if envMap(d.Env)[bridge.EnvStripNative] != "1" || len(d.MountOmitTools) != 0 {
		t.Fatalf("strip: env %v omit %v", d.Env, d.MountOmitTools)
	}

	req = launchReq(t, acphostv1.AgentTrackMode_AGENT_TRACK_MODE_DIRECT_ENDPOINT)
	req.DirectBaseUrl = "https://api.example.test"
	req.DirectApiKey = "sk-SECRET-VALUE"
	req.DirectHeaders = map[string]string{"X-Org": "org-SECRET"}
	req.ConversationModelsRestricted = false
	req.ConversationModels = []*acphostv1.SubagentModelInfo{{Id: "gpt-x", Label: "gpt-x"}, {Id: "ch_1::router-model", Label: "routed"}}
	d = draftFor()
	d.EffectiveTrackMode = req.GetTrackMode()
	if err := customizePiLaunch(context.Background(), req, d); err != nil {
		t.Fatal(err)
	}
	env := envMap(d.Env)
	if env[envAPIKey] != "sk-SECRET-VALUE" || env[bridge.EnvProvider] != directProvider || !d.CrossAgentToolsOnly ||
		!slices.Contains(d.MountExtraTools, "vantaloom_web_search") || !slices.Contains(d.MountExtraTools, "vantaloom_exec") ||
		!slices.Contains(d.MountExtraTools, "vantaloom_process_output") || !d.RestartOnModelChange {
		t.Fatalf("direct: env %v cross %v extra %v restart %v", env, d.CrossAgentToolsOnly, d.MountExtraTools, d.RestartOnModelChange)
	}
	// No secret on disk: every file of the config folder is free of the key and the header value.
	_ = filepath.Walk(env[bridge.EnvAgentDir], func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if s := string(mustRead(t, p)); strings.Contains(s, "SECRET") {
				t.Fatalf("%s holds a secret: %s", p, s)
			}
		}
		return nil
	})
	models := string(mustRead(t, filepath.Join(env[bridge.EnvAgentDir], "models.json")))
	// Direct models go by the part after "channel::" — the same id the bridge selects (bridge.ModelIDFor).
	if !strings.Contains(models, `"baseUrl": "https://api.example.test/v1"`) || !strings.Contains(models, `"X-Org": "$VTL_PI_HEADER_0"`) ||
		!strings.Contains(models, `"id": "router-model"`) || !strings.Contains(models, `"id": "gpt-x"`) {
		t.Fatalf("direct models.json: %s", models)
	}

	req.DirectApiKey = ""
	d = draftFor()
	d.EffectiveTrackMode = req.GetTrackMode()
	if err := customizePiLaunch(context.Background(), req, d); err == nil {
		t.Fatal("a direct launch without a key must fail")
	}
	d = draftFor()
	d.EffectiveTrackMode = acphostv1.AgentTrackMode_AGENT_TRACK_MODE_OFFICIAL_SUBSCRIPTION
	if err := customizePiLaunch(context.Background(), req, d); err == nil {
		t.Fatal("pi has no official track here")
	}
}

// The user's pi instructions and prompt templates come along; skills and MCP servers only when Vantaloom does not take
// them over.
func TestUserConfigBroughtIn(t *testing.T) {
	user := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", user)
	for _, f := range []string{"AGENTS.md", "prompts/fix.md", "skills/s1/SKILL.md"} {
		p := filepath.Join(user, filepath.FromSlash(f))
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		_ = os.WriteFile(p, []byte("---\nname: s1\ndescription: d\n---\nbody"), 0o600)
	}
	_ = os.WriteFile(filepath.Join(user, "mcp.json"), []byte(`{"mcpServers":{"gh":{"url":"https://mcp.example.test","headers":{"Authorization":"Bearer ${GH}"}},"fs":{"command":"npx","args":["fs"],"env":{"TOKEN":"abc"}}}}`), 0o600)

	for _, syncOff := range []bool{false, true} {
		agent := t.TempDir()
		if err := bringUserConfig(user, agent, syncOff); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(agent, "AGENTS.md")); err != nil {
			t.Fatal("AGENTS.md not brought in")
		}
		settings := string(mustRead(t, filepath.Join(agent, "settings.json")))
		_, mcpErr := os.Stat(filepath.Join(agent, "mcp.json"))
		hasSkills := strings.Contains(settings, `"skills"`)
		if !strings.Contains(settings, `"prompts"`) || hasSkills != syncOff || (mcpErr == nil) != syncOff {
			t.Fatalf("syncOff=%v: settings %s, mcp copied %v", syncOff, settings, mcpErr == nil)
		}
	}

	srcs, err := piContextSources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, s := range srcs {
		kinds = append(kinds, s.GetKind()+":"+s.GetName())
		if s.GetKind() == adapterkit.SourceMCP && s.GetName() == "fs" && len(s.GetMcp().GetSecretEnvKeys()) != 1 {
			t.Fatalf("a secret env value is reported by name only: %+v", s.GetMcp())
		}
	}
	for _, want := range []string{"instructions:AGENTS.md", "skill:s1", "mcp:fs", "mcp:gh"} {
		if !slices.Contains(kinds, want) {
			t.Fatalf("context sources %v lack %s", kinds, want)
		}
	}
}

func TestDescribeFindsTheTarballLayout(t *testing.T) {
	dir := t.TempDir()
	name := "pi"
	if runtime.GOOS == "windows" {
		name = "pi.exe"
	}
	nested := filepath.Join(dir, "pi", name)
	_ = os.MkdirAll(filepath.Dir(nested), 0o755)
	if err := os.WriteFile(nested, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	h := adapterkit.NewHandler(piAdapterSpec())
	res, err := h.DescribeAdapter(context.Background(), connect.NewRequest(&acphostv1.DescribeAdapterRequest{ExtraBinDirs: []string{dir}}))
	if err != nil || res.Msg.GetRuntime().GetResolvedPath() != nested || res.Msg.GetRuntime().GetBinaryOrigin() != adapterkit.OriginManaged {
		t.Fatalf("got %q (%s) %v, want %q", res.Msg.GetRuntime().GetResolvedPath(), res.Msg.GetRuntime().GetBinaryOrigin(), err, nested)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
