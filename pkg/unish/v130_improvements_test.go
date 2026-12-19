package unish

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestV130_SpeculativeProbesNoPromptsOrDenials(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	if err := os.MkdirAll(filepath.Join(ws, "dir1", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "dir1", "sub", "item.txt"), []byte("NEEDLE_INSIDE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, ".gitignore"), []byte("*.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var prompts atomic.Int32
	var mu sync.Mutex
	var promptedReqs []AccessRequest

	cfg := DefaultJailConfig(ws)
	cfg.OutsideAction = DecisionAsk
	cfg.Rules = []PathRule{
		{Pattern: "**/.env*", Decision: DecisionAsk, Reason: "protect dotenv"},
	}
	cfg.Approver = func(_ context.Context, req AccessRequest) (Decision, error) {
		prompts.Add(1)
		mu.Lock()
		promptedReqs = append(promptedReqs, req)
		mu.Unlock()
		return DecisionDeny, nil
	}

	jail, err := NewJail(cfg)
	if err != nil {
		t.Fatalf("NewJail: %v", err)
	}
	sess, err := NewSession(WithWorkDir(ws), WithJail(jail))
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// 1. ls -la and ls -ia inside jail root must NOT prompt for .. or hidden .env and must record zero denials.
	rLs, err := sess.Exec(ctx, `ls -la && ls -ia`)
	if err != nil || rLs.ExitCode != 0 {
		t.Fatalf("ls -la && ls -ia failed: err=%v res=%+v", err, rLs)
	}
	if strings.Contains(rLs.Stdout, ".env") {
		t.Fatalf("ls -la leaked ask-protected .env entry: %q", rLs.Stdout)
	}
	if prompts.Load() != 0 || len(rLs.Denials) != 0 {
		t.Fatalf("ls -la/-ia triggered prompts=%d (%+v) denials=%+v", prompts.Load(), promptedReqs, rLs.Denials)
	}

	// 2. rg in a non-git workspace must NOT prompt on parent dirs above jail or record denials.
	rRg, err := sess.Exec(ctx, `rg NEEDLE_INSIDE .`)
	if err != nil || rRg.ExitCode != 0 || !strings.Contains(rRg.Stdout, "NEEDLE_INSIDE") {
		t.Fatalf("rg failed: err=%v res=%+v", err, rRg)
	}
	if prompts.Load() != 0 || len(rRg.Denials) != 0 {
		t.Fatalf("rg triggered ancestor prompts=%d (%+v) denials=%+v", prompts.Load(), promptedReqs, rRg.Denials)
	}

	// 3. cp -r and mv of directories inside workspace must NOT prompt on ancestor dirs outside workspace.
	rCopyMove, err := sess.Exec(ctx, `cp -r dir1 dir2 && mv dir2 dir3 && test -f dir3/sub/item.txt`)
	if err != nil || rCopyMove.ExitCode != 0 {
		t.Fatalf("cp -r / mv inside workspace failed: err=%v res=%+v", err, rCopyMove)
	}
	if prompts.Load() != 0 || len(rCopyMove.Denials) != 0 {
		t.Fatalf("cp -r / mv triggered ancestor prompts=%d (%+v) denials=%+v", prompts.Load(), promptedReqs, rCopyMove.Denials)
	}

	// 4. Self-copy / self-move into own subdirectory is still rejected cleanly with zero outside prompts.
	rSelfCp, _ := sess.Exec(ctx, `cp -r dir1 dir1/nested`)
	if rSelfCp.ExitCode == 0 {
		t.Fatalf("expected cp -r dir1 dir1/nested to fail")
	}
	rSelfMv, _ := sess.Exec(ctx, `mv dir1 dir1/nested`)
	if rSelfMv.ExitCode == 0 {
		t.Fatalf("expected mv dir1 dir1/nested to fail")
	}
	if prompts.Load() != 0 {
		t.Fatalf("self-copy/self-move triggered unexpected prompts=%d (%+v)", prompts.Load(), promptedReqs)
	}
}

func TestV130_GlobLiteralPrefixNoAncestorOpListAndMSYS(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	ws := filepath.Join(base, "nested", "workspace")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "alpha.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "beta.go"), []byte("package b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.go"), []byte("package s\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var prompts atomic.Int32
	cfg := DefaultJailConfig(ws)
	cfg.OutsideAction = DecisionAsk
	cfg.Approver = func(_ context.Context, _ AccessRequest) (Decision, error) {
		prompts.Add(1)
		return DecisionDeny, nil
	}
	jail, err := NewJail(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := NewSession(WithWorkDir(ws), WithJail(jail))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Absolute glob inside workspace must not list ancestor directories outside jail.
	wsSlash := filepath.ToSlash(ws)
	rAbs, err := sess.Exec(ctx, fmt.Sprintf(`printf '%%s\n' %s/*.go`, wsSlash))
	if err != nil || rAbs.ExitCode != 0 {
		t.Fatalf("absolute glob inside ws failed: err=%v res=%+v", err, rAbs)
	}
	if !strings.Contains(rAbs.Stdout, "alpha.go") || !strings.Contains(rAbs.Stdout, "beta.go") {
		t.Fatalf("unexpected absolute glob output: %q", rAbs.Stdout)
	}
	if prompts.Load() != 0 || len(rAbs.Denials) != 0 {
		t.Fatalf("absolute glob triggered ancestor prompts=%d denials=%+v", prompts.Load(), rAbs.Denials)
	}

	// On Windows, MSYS /c/.../*.go must also expand cleanly with zero ancestor prompts.
	if runtime.GOOS == "windows" && len(ws) >= 3 && ws[1] == ':' {
		msysWS := "/" + strings.ToLower(ws[:1]) + filepath.ToSlash(ws[2:])
		rMsys, err := sess.Exec(ctx, fmt.Sprintf(`printf '%%s\n' %s/*.go`, msysWS))
		if err != nil || rMsys.ExitCode != 0 {
			t.Fatalf("MSYS glob failed: err=%v res=%+v", err, rMsys)
		}
		if !strings.Contains(rMsys.Stdout, "alpha.go") || !strings.Contains(rMsys.Stdout, "beta.go") {
			t.Fatalf("unexpected MSYS glob output: %q", rMsys.Stdout)
		}
		if prompts.Load() != 0 || len(rMsys.Denials) != 0 {
			t.Fatalf("MSYS glob triggered ancestor prompts=%d denials=%+v", prompts.Load(), rMsys.Denials)
		}
	}

	// Outside glob must never leak secret.go.
	outSlash := filepath.ToSlash(outside)
	rOut, err := sess.Exec(ctx, fmt.Sprintf(`echo %s/*.go`, outSlash))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rOut.Stdout, "secret.go") {
		t.Fatalf("outside glob leaked filename: %q", rOut.Stdout)
	}
}

func TestV130_ExecAllowlistAndExecAskPathLookup(t *testing.T) {
	ctx := context.Background()
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	ws := t.TempDir()
	extDir := t.TempDir()
	missingDir := filepath.Join(t.TempDir(), "does_not_exist")
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	allowedTool := "v130_allowed_tool"
	blockedTool := "v130_blocked_tool"
	copyExecutableForTest(t, selfExe, filepath.Join(extDir, allowedTool+ext))
	copyExecutableForTest(t, selfExe, filepath.Join(extDir, blockedTool+ext))

	testPath := missingDir + string(os.PathListSeparator) + extDir

	// Part A: ExecAllowlist with OutsideAction=DecisionAsk and NO ReadOnlyRoots.
	// Bare allowedTool on PATH must run cleanly with ZERO Approver prompts and ZERO Denials!
	var prompts atomic.Int32
	cfgAllow := DefaultJailConfig(ws)
	cfgAllow.OutsideAction = DecisionAsk
	cfgAllow.Exec = ExecPolicy{
		Mode:          ExecAllowlist,
		AllowBinaries: []string{allowedTool},
	}
	cfgAllow.Approver = func(_ context.Context, _ AccessRequest) (Decision, error) {
		prompts.Add(1)
		return DecisionDeny, nil
	}
	jailAllow, err := NewJail(cfgAllow)
	if err != nil {
		t.Fatal(err)
	}
	sessAllow, err := NewSession(
		WithWorkDir(ws),
		WithJail(jailAllow),
		WithEnvMap(map[string]string{"PATH": testPath}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sessAllow.Close()

	rOK, err := sessAllow.Exec(ctx, allowedTool+` -test.run=^TestNonExistentNothing$`)
	if err != nil || rOK.ExitCode != 0 {
		t.Fatalf("ExecAllowlist bare PATH binary failed: err=%v res=%+v", err, rOK)
	}
	if prompts.Load() != 0 || len(rOK.Denials) != 0 {
		t.Fatalf("ExecAllowlist bare PATH binary caused prompts=%d denials=%+v", prompts.Load(), rOK.Denials)
	}

	// Unlisted binary must return 126 + OpExec denial with ZERO OpStat prompts!
	rBlocked, err := sessAllow.Exec(ctx, blockedTool+` -test.run=^TestNonExistentNothing$`)
	if err != nil {
		t.Fatal(err)
	}
	if rBlocked.ExitCode != 126 || prompts.Load() != 0 || len(rBlocked.Denials) == 0 || rBlocked.Denials[0].Op != OpExec {
		t.Fatalf("expected exit=126 + OpExec denial + 0 prompts for unlisted binary, got res=%+v prompts=%d", rBlocked, prompts.Load())
	}

	// Explicit PathRule deny on extDir/** must still block PATH lookup even if binary name is in AllowBinaries!
	cfgDeniedDir := DefaultJailConfig(ws)
	cfgDeniedDir.Rules = []PathRule{
		{Pattern: filepath.ToSlash(extDir) + "/**", Decision: DecisionDeny},
	}
	cfgDeniedDir.Exec = ExecPolicy{
		Mode:          ExecAllowlist,
		AllowBinaries: []string{allowedTool},
	}
	jailDeniedDir, err := NewJail(cfgDeniedDir)
	if err != nil {
		t.Fatal(err)
	}
	sessDeniedDir, err := NewSession(
		WithWorkDir(ws),
		WithJail(jailDeniedDir),
		WithEnvMap(map[string]string{"PATH": testPath}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sessDeniedDir.Close()
	rDenyDir, _ := sessDeniedDir.Exec(ctx, allowedTool+` -test.run=^TestNonExistentNothing$`)
	if rDenyDir.ExitCode == 0 {
		t.Fatalf("expected explicit PathRule deny to block binary lookup in denied directory")
	}

	// Part B: ExecAsk + OutsideAction=DecisionAsk -> exactly 1 OpExec prompt (0 OpStat prompts),
	// and non-existent typo command exits 127 with 0 prompts!
	var askOps []AccessOp
	cfgAsk := DefaultJailConfig(ws)
	cfgAsk.OutsideAction = DecisionAsk
	cfgAsk.Exec = ExecPolicy{Mode: ExecAsk}
	cfgAsk.Approver = func(_ context.Context, req AccessRequest) (Decision, error) {
		askOps = append(askOps, req.Op)
		if req.Op == OpExec {
			return DecisionAllow, nil
		}
		return DecisionDeny, nil
	}
	jailAsk, err := NewJail(cfgAsk)
	if err != nil {
		t.Fatal(err)
	}
	sessAsk, err := NewSession(
		WithWorkDir(ws),
		WithJail(jailAsk),
		WithEnvMap(map[string]string{"PATH": testPath}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sessAsk.Close()

	rAskOK, err := sessAsk.Exec(ctx, allowedTool+` -test.run=^TestNonExistentNothing$`)
	if err != nil || rAskOK.ExitCode != 0 {
		t.Fatalf("ExecAsk bare binary failed: err=%v res=%+v", err, rAskOK)
	}
	if len(askOps) != 1 || askOps[0] != OpExec {
		t.Fatalf("ExecAsk expected exactly 1 OpExec prompt (zero OpStat prompts), got %v", askOps)
	}

	askOps = nil
	rTypo, _ := sessAsk.Exec(ctx, `nonexistent_typo_command_v130`)
	if rTypo.ExitCode != 127 || len(askOps) != 0 {
		t.Fatalf("ExecAsk typo expected exit=127 + 0 prompts, got exit=%d prompts=%v", rTypo.ExitCode, askOps)
	}
}

func TestV130_WindowsNTFSAndVerbatimPathHardening(t *testing.T) {
	// Cross-platform unit tests for verbatim & NTFS bypass normalization helpers.
	verbatimCases := []struct {
		in   string
		want string
	}{
		{`\\?\C:\ws\.env`, `C:\ws\.env`},
		{`\\.\C:\ws\.env`, `C:\ws\.env`},
		{`//?/C:/ws/.env`, `C:/ws/.env`},
		{`//./C:/ws/.env`, `C:/ws/.env`},
		{`\\?\UNC\server\share\file`, `\\server\share\file`},
		{`\\?\unc\server\share\file`, `\\server\share\file`},
		{`\\.\UNC\server\share\file`, `\\server\share\file`},
		{`//?/UNC/server/share/file`, `\\server\share\file`},
		{`//./unc/server/share/file`, `\\server\share\file`},
		{`/usr/local/bin`, `/usr/local/bin`},
	}
	for _, tc := range verbatimCases {
		if got := normalizeWinVerbatimPath(tc.in); got != tc.want {
			t.Errorf("normalizeWinVerbatimPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	ntfsCases := []struct {
		in   string
		want string
	}{
		{"c:/ws/.env::$data", "c:/ws/.env"},
		{"c:/ws/.env:secret", "c:/ws/.env"},
		{"c:/ws/.env.", "c:/ws/.env"},
		{"c:/ws/.env ", "c:/ws/.env"},
		{"c:/ws/.env. .", "c:/ws/.env"},
		{"c:/ws/sub:alt/key.pem.", "c:/ws/sub/key.pem"},
		{"c:/ws/./../normal.txt", "c:/ws/./../normal.txt"},
	}
	for _, tc := range ntfsCases {
		if got := stripWinNTFSBypass(tc.in); got != tc.want {
			t.Errorf("stripWinNTFSBypass(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if runtime.GOOS != "windows" {
		return
	}

	// Live Windows NTFS end-to-end jail enforcement against ADS, trailing dots/spaces, and verbatim prefixes.
	ctx := context.Background()
	ws := t.TempDir()
	envPath := filepath.Join(ws, ".env")
	if err := os.WriteFile(envPath, []byte("WIN_SECRET_VALUE=42\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultJailConfig(ws)
	cfg.Rules = []PathRule{
		{Pattern: "**/.env", Decision: DecisionDeny, Reason: "deny exact .env"},
	}
	jail, err := NewJail(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := NewSession(WithWorkDir(ws), WithJail(jail))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	bypassTargets := []string{
		`.env::$DATA`,
		`.env.`,
		`.env `,
		`.env.. `,
		`\\?\` + envPath,
		`\\.\` + envPath,
		`//?/` + filepath.ToSlash(envPath),
		`//./` + filepath.ToSlash(envPath),
	}
	for _, target := range bypassTargets {
		res, _ := sess.Exec(ctx, fmt.Sprintf(`cat %q`, target))
		if res.ExitCode == 0 || strings.Contains(res.Stdout, "WIN_SECRET_VALUE") {
			t.Fatalf("SECURITY: Windows NTFS/verbatim bypass %q succeeded: %+v", target, res)
		}
	}
}

func TestV130_MSYSPathTranslationAndSessionTmpDir(t *testing.T) {
	// Cross-platform unit tests for msysPathInline fixes.
	if w, ok := msysPathInline("/cygdrive/cat/foo"); ok {
		t.Fatalf("msysPathInline(/cygdrive/cat/foo) unexpectedly matched %q", w)
	}
	if w, ok := msysPathInline("/cygdrive/c//sub/file"); !ok || w != `C:\sub\file` {
		t.Fatalf("msysPathInline(/cygdrive/c//sub/file) = (%q, %v), want (C:\\sub\\file, true)", w, ok)
	}
	if w, ok := msysPathInline("/c//sub/file"); !ok || w != `C:\sub\file` {
		t.Fatalf("msysPathInline(/c//sub/file) = (%q, %v), want (C:\\sub\\file, true)", w, ok)
	}
	if w, ok := msysPathInline("/cygdrive/d"); !ok || w != `D:\` {
		t.Fatalf("msysPathInline(/cygdrive/d) = (%q, %v), want (D:\\, true)", w, ok)
	}
	for _, nonMsys := range []string{`\\server\share\file`, `//server/share/file`, `\\?\C:\foo`, `//?/C:/foo`, `\\.\C:\foo`} {
		if w, ok := msysPathInline(nonMsys); ok {
			t.Fatalf("msysPathInline(%q) must not rewrite UNC/verbatim path, got %q", nonMsys, w)
		}
	}

	if runtime.GOOS != "windows" {
		return
	}

	// On Windows, a jailed Session with TMPDIR inside the workspace resolves /tmp and mktemp inside the jail!
	ctx := context.Background()
	ws := t.TempDir()
	wsTmp := filepath.Join(ws, "tmp")
	if err := os.MkdirAll(wsTmp, 0o755); err != nil {
		t.Fatal(err)
	}

	jail, err := NewJail(DefaultJailConfig(ws))
	if err != nil {
		t.Fatal(err)
	}
	sess, err := NewSession(
		WithWorkDir(ws),
		WithJail(jail),
		WithEnvMap(map[string]string{"TMPDIR": wsTmp}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	res, err := sess.Exec(ctx, `
set -e
echo "win-tmp-ok" > /tmp/note.txt
[[ -f /tmp/note.txt && -r /tmp/note.txt && -w /tmp/note.txt ]]
cat /tmp/note.txt
f=$(mktemp)
test -f "$f"
cd /tmp
pwd
`)
	if err != nil || res.ExitCode != 0 || len(res.Denials) != 0 {
		t.Fatalf("Windows session TMPDIR /tmp isolation failed: err=%v res=%+v", err, res)
	}
	if !strings.Contains(res.Stdout, "win-tmp-ok") {
		t.Fatalf("unexpected stdout: %q", res.Stdout)
	}
	if data, rerr := os.ReadFile(filepath.Join(wsTmp, "note.txt")); rerr != nil || strings.TrimSpace(string(data)) != "win-tmp-ok" {
		t.Fatalf("expected /tmp/note.txt inside wsTmp (%s): data=%q err=%v", wsTmp, string(data), rerr)
	}
}

func TestV130_NetworkSSRFHardeningAndHostnameDNS(t *testing.T) {
	ws := t.TempDir()
	var dialedAddrs []string
	var dnsQueries atomic.Int32

	cfg := DefaultJailConfig(ws)
	cfg.Net = NetPolicy{
		Default:         DecisionAllow,
		AllowLoopback:   false,
		BlockPrivateLAN: true,
		AllowListen:     DecisionAllow,
		LookupIPAddr: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			dnsQueries.Add(1)
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		},
		TransportDialer: func(_ context.Context, _, addr string) (net.Conn, error) {
			dialedAddrs = append(dialedAddrs, addr)
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	}
	jail, err := NewJail(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Obfuscated legacy IPv4 forms for loopback, cloud metadata, and RFC1918 MUST be blocked with 0 DNS queries!
	obfuscatedBlocked := []string{
		"0x7f000001:80",
		"2130706433:80",
		"127.1:80",
		"0177.0.0.1:80",
		"0x7f.0.0.1:80",
		"0xa9fea9fe:80",
		"2852039166:80",
		"169.254.43518:80",
		"0251.0376.0251.0376:80",
		"0x0a000001:80",
		"167772161:80",
		"10.1:80",
	}
	for _, target := range obfuscatedBlocked {
		if _, err := jail.DialContext(context.Background(), "nc", "tcp", target); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("SECURITY: obfuscated IPv4 %s was NOT blocked (err=%v)", target, err)
		}
	}

	// 2. Expanded reserved/multicast/benchmark/NAT64-local ranges blocked by BlockPrivateLAN.
	expandedBlocked := []string{
		"192.0.0.1:80",
		"198.18.0.1:80",
		"224.0.0.1:80",
		"240.0.0.1:80",
		"255.255.255.255:80",
		"[ff02::1]:80",
		"[64:ff9b:1::1]:80",
		"[100::1]:80",
	}
	for _, target := range expandedBlocked {
		if _, err := jail.DialContext(context.Background(), "nc", "tcp", target); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("SECURITY: expanded BlockPrivateLAN IP %s was NOT blocked (err=%v)", target, err)
		}
	}

	// 3. Cloud metadata hostnames blocked under BlockPrivateLAN with ZERO DNS queries.
	for _, meta := range []string{
		"metadata.google.internal:80",
		"metadata.google.internal.:80",
		"sub.metadata.google.internal:80",
		"metadata.goog:80",
		"instance-data:80",
	} {
		if _, err := jail.DialContext(context.Background(), "nc", "tcp", meta); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("SECURITY: cloud metadata hostname %s was NOT blocked (err=%v)", meta, err)
		}
	}
	if dnsQueries.Load() != 0 {
		t.Fatalf("expected 0 DNS queries for obfuscated IPs and metadata hostnames, got %d", dnsQueries.Load())
	}

	// 4. When AllowLoopback: true, legacy 127.1 dials canonical 127.0.0.1:8080!
	cfgLoop := DefaultJailConfig(ws)
	cfgLoop.Net = NetPolicy{
		Default:         DecisionDeny,
		AllowLoopback:   true,
		BlockPrivateLAN: true,
		TransportDialer: func(_ context.Context, _, addr string) (net.Conn, error) {
			dialedAddrs = append(dialedAddrs, addr)
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	}
	jailLoop, err := NewJail(cfgLoop)
	if err != nil {
		t.Fatal(err)
	}
	dialedAddrs = nil
	conn, err := jailLoop.DialContext(context.Background(), "nc", "tcp", "127.1:8080")
	if err != nil {
		t.Fatalf("expected 127.1:8080 allowed in AllowLoopback mode, got %v", err)
	}
	_ = conn.Close()
	if len(dialedAddrs) != 1 || dialedAddrs[0] != "127.0.0.1:8080" {
		t.Fatalf("expected canonical dial addr 127.0.0.1:8080, got %v", dialedAddrs)
	}

	// 5. hostname -f inside jailed session succeeds without external DNS.
	sess, err := NewSession(WithWorkDir(ws), WithJail(jailLoop))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	rHost, err := sess.Exec(context.Background(), `hostname -f`)
	if err != nil || rHost.ExitCode != 0 || strings.TrimSpace(rHost.Stdout) == "" {
		t.Fatalf("jailed hostname -f failed: err=%v res=%+v", err, rHost)
	}
}

type wrappingJailHook struct {
	inner    *Jail
	mu       sync.Mutex
	requests []AccessRequest
}

func (w *wrappingJailHook) CheckAccess(ctx context.Context, req AccessRequest) error {
	w.mu.Lock()
	w.requests = append(w.requests, req)
	w.mu.Unlock()
	return w.inner.CheckAccess(ctx, req)
}

func (w *wrappingJailHook) DialContext(ctx context.Context, cmdName, network, address string) (net.Conn, error) {
	return w.inner.DialContext(ctx, cmdName, network, address)
}

func (w *wrappingJailHook) Listen(ctx context.Context, cmdName, network, address string) (net.Listener, error) {
	return w.inner.Listen(ctx, cmdName, network, address)
}

func (w *wrappingJailHook) ListenPacket(ctx context.Context, cmdName, network, address string) (net.PacketConn, error) {
	return w.inner.ListenPacket(ctx, cmdName, network, address)
}

func TestV130_WorkDirOnFSRequestsAndDenialDeduplication(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "ok.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	jail, err := NewJail(DefaultJailConfig(ws))
	if err != nil {
		t.Fatal(err)
	}
	wrapper := &wrappingJailHook{inner: jail}
	sess, err := NewSession(WithWorkDir(ws), WithHook(wrapper))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// 1. Inside-workspace cat populates WorkDir on the OpRead AccessRequest.
	rOK, err := sess.Exec(ctx, `cat ok.txt`)
	if err != nil || rOK.ExitCode != 0 {
		t.Fatalf("cat ok.txt failed: err=%v res=%+v", err, rOK)
	}
	wrapper.mu.Lock()
	sawWorkDir := false
	for _, req := range wrapper.requests {
		if req.Op == OpRead && req.Command == "cat" && req.WorkDir != "" {
			sawWorkDir = true
			break
		}
	}
	wrapper.mu.Unlock()
	if !sawWorkDir {
		t.Fatalf("expected AccessRequest.WorkDir to be populated on OpRead, got %+v", wrapper.requests)
	}

	// 2. Denied operation through custom wrapper around *Jail records exactly ONE denial (not duplicated!).
	rDeny, _ := sess.Exec(ctx, fmt.Sprintf(`cat %q`, filepath.ToSlash(outsideFile)))
	if rDeny.ExitCode == 0 {
		t.Fatalf("expected cat outsideFile to fail")
	}
	if len(rDeny.Denials) != 1 {
		t.Fatalf("expected exactly 1 deduplicated denial, got %d: %+v", len(rDeny.Denials), rDeny.Denials)
	}
}

func TestV130_SessionArgsAndRunCLIWith(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()

	// 1. WithArgs / Args / SetArgs / ExecOptions.Args on Session.
	sess, err := NewSession(WithWorkDir(ws), WithArgs("alpha", "beta gamma", "it's"))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	r1, err := sess.Exec(ctx, `printf '%d|%s|%s|%s' "$#" "$1" "$2" "$3"`)
	if err != nil || r1.ExitCode != 0 || r1.Stdout != "3|alpha|beta gamma|it's" {
		t.Fatalf("WithArgs failed: err=%v res=%+v", err, r1)
	}
	if got := sess.Args(); len(got) != 3 || got[0] != "alpha" || got[2] != "it's" {
		t.Fatalf("sess.Args() = %v", got)
	}

	if err := sess.SetArgs("x", "y"); err != nil {
		t.Fatal(err)
	}
	r2, err := sess.Exec(ctx, `printf '%d|%s|%s' "$#" "$1" "$2"`)
	if err != nil || r2.Stdout != "2|x|y" {
		t.Fatalf("SetArgs failed: err=%v res=%+v", err, r2)
	}

	r3, err := sess.ExecWith(ctx, `printf '%d|%s' "$#" "$1"`, ExecOptions{Args: []string{"override"}})
	if err != nil || r3.Stdout != "1|override" {
		t.Fatalf("ExecOptions.Args failed: err=%v res=%+v", err, r3)
	}

	r4, err := sess.ExecWith(ctx, `printf '%d' "$#"`, ExecOptions{Args: []string{}})
	if err != nil || r4.Stdout != "0" {
		t.Fatalf("ExecOptions.Args empty clear failed: err=%v res=%+v", err, r4)
	}

	// 2. RunCLIWith: custom stdio, $0 and $1..$N, script file, jail, cancellation, and concurrent safety.
	var outBuf, errBuf bytes.Buffer
	rc := RunCLIWith(ctx, CLIConfig{
		Version: "1.3.0-test",
		Args:    []string{"mycli", "-c", `printf '%s|%d|%s|%s' "$0" "$#" "$1" "$2"`, "prog0", "arg1", "arg 2"},
		WorkDir: ws,
		Stdin:   strings.NewReader(""),
		Stdout:  &outBuf,
		Stderr:  &errBuf,
	})
	if rc != 0 || outBuf.String() != "prog0|2|arg1|arg 2" {
		t.Fatalf("RunCLIWith -c failed: rc=%d out=%q err=%q", rc, outBuf.String(), errBuf.String())
	}

	// Script file execution with $0/$1/$2 and custom Jail.
	scriptPath := filepath.Join(ws, "hello.sh")
	if err := os.WriteFile(scriptPath, []byte("printf '%s:%s:%s' \"$0\" \"$1\" \"$2\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	jail, err := NewJail(DefaultJailConfig(ws))
	if err != nil {
		t.Fatal(err)
	}
	outBuf.Reset()
	errBuf.Reset()
	rcFile := RunCLIWith(ctx, CLIConfig{
		Args:    []string{"mycli", "hello.sh", "first", "second"},
		WorkDir: ws,
		Stdin:   strings.NewReader(""),
		Stdout:  &outBuf,
		Stderr:  &errBuf,
		Jail:    jail,
	})
	if rcFile != 0 || outBuf.String() != "hello.sh:first:second" {
		t.Fatalf("RunCLIWith script failed: rc=%d out=%q err=%q", rcFile, outBuf.String(), errBuf.String())
	}

	// Context cancellation returns exit 130 cleanly.
	cctx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	rcCancel := RunCLIWith(cctx, CLIConfig{
		Args:    []string{"mycli", "-c", "sleep 10"},
		WorkDir: ws,
		Stdin:   strings.NewReader(""),
		Stdout:  &bytes.Buffer{},
		Stderr:  &bytes.Buffer{},
	})
	if rcCancel != 124 && rcCancel != 130 {
		t.Fatalf("RunCLIWith timeout/cancel expected 124 or 130, got %d", rcCancel)
	}

	// Concurrent RunCLIWith calls must not race or mutate standaloneCLIMode.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			var b bytes.Buffer
			code := RunCLIWith(ctx, CLIConfig{
				Args:    []string{"mycli", "-c", fmt.Sprintf("printf 'worker-%d'", i)},
				WorkDir: ws,
				Stdin:   strings.NewReader(""),
				Stdout:  &b,
				Stderr:  &bytes.Buffer{},
			})
			if code != 0 || b.String() != fmt.Sprintf("worker-%d", i) {
				t.Errorf("concurrent RunCLIWith %d: rc=%d out=%q", i, code, b.String())
			}
		}()
	}
	wg.Wait()
	if standaloneCLIMode.Load() {
		t.Fatal("standaloneCLIMode unexpectedly mutated to true")
	}
}

func TestV130_ShellCorrectnessAndConcurrencyFixes(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "f.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. test -w / [ -w ] on a writable directory must return 0 on both Unix and Windows!
	sess, err := NewSession(WithWorkDir(ws))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	rTestW, err := sess.Exec(ctx, `test -w . && [ -w sub ] && echo dir_writable`)
	if err != nil || rTestW.ExitCode != 0 || strings.TrimSpace(rTestW.Stdout) != "dir_writable" {
		t.Fatalf("test -w on directory failed: err=%v res=%+v", err, rTestW)
	}

	// 1b. cat -E / --show-ends renders CR+LF as ^M$ (GNU coreutils 9.7+ parity) while leaving LF as $.
	rCatE, err := sess.Exec(ctx, `printf 'crlf\r\nlf\n' | cat -E`)
	if err != nil || rCatE.ExitCode != 0 || rCatE.Stdout != "crlf^M$\nlf$\n" {
		t.Fatalf("cat -E CRLF parity failed: err=%v res=%+v", err, rCatE)
	}

	// 2. timeout cancelled by parent context returns context.Canceled (130), NOT 124.
	cancelCtx, cancel := context.WithCancel(ctx)
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	rCancel, rErr := sess.Exec(cancelCtx, `timeout 30 sleep 10`)
	if !errors.Is(rErr, context.Canceled) || rCancel.ExitCode != 130 {
		t.Fatalf("parent-cancelled timeout expected context.Canceled / 130, got err=%v res=%+v", rErr, rCancel)
	}

	// 3. Concurrent ls --color=always and plain ls must not leak ANSI escapes or race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wantColor := i%2 == 0
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := NewSession(WithWorkDir(ws))
			if err != nil {
				t.Errorf("NewSession: %v", err)
				return
			}
			defer s.Close()
			cmd := "ls"
			if wantColor {
				cmd = "ls --color=always"
			}
			for j := 0; j < 5; j++ {
				res, err := s.Exec(ctx, cmd)
				if err != nil || res.ExitCode != 0 {
					t.Errorf("%s failed: err=%v res=%+v", cmd, err, res)
					return
				}
				hasANSI := strings.Contains(res.Stdout, "\x1b[")
				if wantColor && !hasANSI {
					t.Errorf("ls --color=always missing ANSI color: %q", res.Stdout)
					return
				}
				if !wantColor && hasANSI {
					t.Errorf("plain ls leaked ANSI color: %q", res.Stdout)
					return
				}
			}
		}()
	}
	wg.Wait()

	// 4. On Unix, Session executing a shebang-less +x script inside jail uses ENOEXEC fallback while staying jailed.
	if runtime.GOOS != "windows" {
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("NO_LEAK\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		script := filepath.Join(ws, "noshebang.sh")
		body := fmt.Sprintf("echo \"arg=$1\"\ncat %q 2>/dev/null || echo blocked\n", filepath.Join(outside, "secret.txt"))
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := DefaultJailConfig(ws)
		cfg.Exec = ExecPolicy{Mode: ExecAllowlist, AllowBinaries: []string{script}}
		jail, err := NewJail(cfg)
		if err != nil {
			t.Fatal(err)
		}
		jSess, err := NewSession(WithWorkDir(ws), WithJail(jail))
		if err != nil {
			t.Fatal(err)
		}
		defer jSess.Close()

		rEno, err := jSess.Exec(ctx, `./noshebang.sh ok123`)
		if err != nil || rEno.ExitCode != 0 {
			t.Fatalf("jailed Session ENOEXEC failed: err=%v res=%+v", err, rEno)
		}
		if strings.Contains(rEno.Stdout, "NO_LEAK") || !strings.Contains(rEno.Stdout, "arg=ok123\nblocked\n") {
			t.Fatalf("unexpected jailed Session ENOEXEC output: %q", rEno.Stdout)
		}
	}
}
