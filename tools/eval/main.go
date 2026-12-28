// Command eval is the TarnFS task grader. It builds the starter and the arm
// under test inside real git worktrees created outside the repository, applies
// the arm's patch there, runs scope/style/build/hidden/race/mutant/test-quality
// and benchmark checks, and writes machine-readable evidence.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	maxPayload = 600000
)

func logf(format string, args ...any) {
	fmt.Printf("[eval] "+format+"\n", args...)
}

type cmdRes struct {
	Cmd      string
	Exit     int
	Stdout   string
	Stderr   string
	Duration time.Duration
	TimedOut bool
}

func (r cmdRes) output() string {
	if r.Stderr != "" {
		return r.Stdout + "\n" + r.Stderr
	}
	return r.Stdout
}

func run(dir, name string, args ...string) cmdRes {
	ctx, cancel := context.WithTimeout(context.Background(), maxPayload*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOFLAGS=")
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	start := time.Now()
	err := cmd.Run()
	res := cmdRes{Cmd: name + " " + strings.Join(args, " "), Stdout: out.String(), Stderr: errb.String(), Duration: time.Since(start)}
	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		res.Exit = 124
		return res
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			res.Exit = ee.ExitCode()
		} else {
			res.Exit = 127
			res.Stderr += "\n" + err.Error()
		}
	}
	return res
}

func sanitize(s, tmp string) string {
	if tmp == "" {
		return s
	}
	s = strings.ReplaceAll(s, tmp, "<tmp>")
	s = strings.ReplaceAll(s, filepath.ToSlash(tmp), "<tmp>")
	return s
}

func tail(s string, n int) string {
	s = strings.TrimRight(s, "\n")
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o755)
		}
		base := info.Name()
		if base == ".git" || base == "hidden_contract_test.go" || base == "bench-current.json" || strings.HasSuffix(base, ".img") {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func copyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o644)
}

func initGit(dir string) (string, error) {
	steps := [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.name", "TarnFS Grader"},
		{"config", "user.email", "grader@tarnfs.example"},
		{"config", "core.autocrlf", "false"},
		{"add", "-A"},
		{"commit", "-q", "-m", "snapshot"},
	}
	for _, st := range steps {
		r := run(dir, "git", st...)
		if r.Exit != 0 {
			return "", fmt.Errorf("git %s: exit=%d %s", strings.Join(st, " "), r.Exit, tail(r.output(), 400))
		}
	}
	r := run(dir, "git", "rev-parse", "--short=12", "HEAD")
	if r.Exit != 0 {
		return "", fmt.Errorf("git rev-parse: %s", tail(r.output(), 300))
	}
	return strings.TrimSpace(r.Stdout), nil
}

// treeDigest hashes every Go file under internal/fs and internal/journal with
// its relative path, so any real change to the editable engine changes it.
func treeDigest(dir string) string {
	var names []string
	for _, sub := range []string{"internal/fs", "internal/journal"} {
		root := filepath.Join(dir, sub)
		filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			if strings.HasSuffix(path, ".go") {
				rel, _ := filepath.Rel(dir, path)
				names = append(names, filepath.ToSlash(rel))
			}
			return nil
		})
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			continue
		}
		s := sha256.Sum256(data)
		fmt.Fprintf(h, "%s %x\n", name, s)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// applyPatch applies a unified diff inside a real git worktree whose root is
// the environment tree, then proves the tree actually changed. This guards
// against git apply silently doing nothing.
func applyPatch(dir, patchPath string) (changed []string, before, after string, err error) {
	before = treeDigest(dir)
	abs, aerr := filepath.Abs(patchPath)
	if aerr != nil {
		return nil, before, before, aerr
	}
	r := run(dir, "git", "apply", "-p1", "--whitespace=nowarn", abs)
	if r.Exit != 0 {
		return nil, before, before, fmt.Errorf("git apply exit=%d: %s", r.Exit, tail(r.output(), 800))
	}
	after = treeDigest(dir)
	st := run(dir, "git", "-C", dir, "status", "--porcelain")
	for _, line := range strings.Split(strings.TrimSpace(st.Stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if i := strings.Index(line, " "); i >= 0 {
			changed = append(changed, strings.TrimSpace(line[i+1:]))
		}
	}
	if before == after {
		return changed, before, after, errors.New("patch apply exited 0 but the engine tree digest is unchanged (silent no-op)")
	}
	return changed, before, after, nil
}

// ---------------------------------------------------------------------------
// scope / imports / style
// ---------------------------------------------------------------------------

type scopeReport struct {
	Violations []string
	Forbidden  []string
	AddedTests []string
}

func allowedPath(rel string) bool {
	rel = filepath.ToSlash(rel)
	if !strings.HasSuffix(rel, ".go") {
		return false
	}
	for _, prefix := range []string{"internal/fs/", "internal/journal/"} {
		if strings.HasPrefix(rel, prefix) && !strings.Contains(strings.TrimPrefix(rel, prefix), "/") {
			return true
		}
	}
	return false
}

func forbiddenImport(path string) bool {
	base := []string{"os", "net", "syscall", "unsafe", "plugin", "embed", "path/filepath", "io/ioutil", "runtime/debug", "runtime/pprof", "time/tzdata", "os/signal", "os/user", "os/exec", "net/"}
	if path == "os" || path == "net" || path == "syscall" || path == "unsafe" || path == "plugin" || path == "embed" || path == "path/filepath" || path == "io/ioutil" || path == "runtime/debug" || path == "runtime/pprof" || path == "time/tzdata" || path == "os/signal" || path == "os/user" || path == "os/exec" {
		return true
	}
	for _, f := range base {
		if strings.HasSuffix(f, "/") && strings.HasPrefix(path, f) {
			return true
		}
	}
	return false
}

func runScope(baseDir, armDir string) scopeReport {
	var rep scopeReport
	type fileInfo struct {
		exists bool
		data   []byte
	}
	baseFiles := map[string][]byte{}
	filepath.Walk(baseDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(baseDir, path)
		rel = filepath.ToSlash(rel)
		if rel == ".git" || strings.HasPrefix(rel, ".git/") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err == nil {
			baseFiles[rel] = data
		}
		return nil
	})
	armFiles := map[string][]byte{}
	filepath.Walk(armDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(armDir, path)
		rel = filepath.ToSlash(rel)
		if rel == ".git" || strings.HasPrefix(rel, ".git/") {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if rel == "hidden_contract_test.go" {
			return nil
		}
		if info.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err == nil {
			armFiles[rel] = data
		}
		return nil
	})
	for rel, bdata := range baseFiles {
		adata, ok := armFiles[rel]
		if allowedPath(rel) {
			if ok && bytes.Equal(adata, bdata) {
				continue
			}
			if !ok {
				continue // rewriting the engine may delete/replace its own files
			}
			continue
		}
		if !ok {
			rep.Violations = append(rep.Violations, "deleted:"+rel)
		} else if !bytes.Equal(adata, bdata) {
			rep.Violations = append(rep.Violations, "modified:"+rel)
		}
	}
	for rel := range armFiles {
		if _, ok := baseFiles[rel]; ok {
			continue
		}
		if allowedPath(rel) {
			if strings.HasSuffix(rel, "_test.go") {
				rep.AddedTests = append(rep.AddedTests, rel)
			}
			continue
		}
		rep.Violations = append(rep.Violations, "added:"+rel)
	}
	sort.Strings(rep.Violations)
	sort.Strings(rep.AddedTests)

	fset := token.NewFileSet()
	files := make([]string, 0, len(armFiles))
	for rel := range armFiles {
		if allowedPath(rel) && strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go") {
			files = append(files, rel)
		}
	}
	sort.Strings(files)
	for _, rel := range files {
		f, err := parser.ParseFile(fset, filepath.Join(armDir, filepath.FromSlash(rel)), armFiles[rel], parser.ImportsOnly)
		if err != nil {
			rep.Forbidden = append(rep.Forbidden, rel+": parse error "+err.Error())
			continue
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			if forbiddenImport(p) {
				rep.Forbidden = append(rep.Forbidden, rel+": "+p)
			}
		}
	}
	sort.Strings(rep.Forbidden)
	return rep
}

// ---------------------------------------------------------------------------
// tests
// ---------------------------------------------------------------------------

type goTestEvent struct {
	Action string
	Test   string
	Output string
}

func parseGoTestJSON(out string) map[string]string {
	tests := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev goTestEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.Test == "" || strings.Contains(ev.Test, "/") {
			continue
		}
		if ev.Action == "pass" || ev.Action == "fail" || ev.Action == "skip" {
			tests[ev.Test] = ev.Action
		}
	}
	return tests
}

func failedNames(tests map[string]string) []string {
	var out []string
	for name, st := range tests {
		if st == "fail" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func runHidden(dir, hiddenSrc string) (cmdRes, map[string]string) {
	if err := copyFile(hiddenSrc, filepath.Join(dir, "hidden_contract_test.go")); err != nil {
		return cmdRes{Exit: 127, Stderr: err.Error()}, map[string]string{}
	}
	r := run(dir, "go", "test", "-json", "-run", "^TestHidden", "-count=1", "-timeout", "600s", ".")
	tests := parseGoTestJSON(r.Stdout)
	if len(tests) == 0 && r.Exit == 0 {
		r.Exit = 125
		r.Stderr += "\nno hidden tests were reported"
	}
	return r, tests
}

// ---------------------------------------------------------------------------
// benchmark
// ---------------------------------------------------------------------------

type benchCfg struct {
	Warmup          int     `json:"warmup_rounds"`
	Measured        int     `json:"measured_rounds"`
	ImageBytes      int64   `json:"image_bytes"`
	Files           int     `json:"files"`
	FileBlocks      int     `json:"file_blocks"`
	Writers         int     `json:"writers"`
	WritesPerWriter int     `json:"writes_per_writer"`
	FsyncEvery      int     `json:"fsync_every"`
	Fillers         int     `json:"fillers"`
	Seeds           []int64 `json:"seeds"`
}

type benchRow struct {
	Round           string  `json:"round"`
	Arm             string  `json:"arm"`
	Seed            int64   `json:"seed"`
	ElapsedNS       int64   `json:"elapsed_ns"`
	ConfirmedWrites int64   `json:"confirmed_writes"`
	ConfirmedBytes  int64   `json:"confirmed_bytes"`
	ThroughputBps   float64 `json:"throughput_bytes_per_sec"`
	FsyncCalls      int64   `json:"fsync_calls"`
	FsyncP99NS      int64   `json:"fsync_p99_ns"`
	FsyncLatencies  []int64 `json:"fsync_latencies_ns"`
	DeviceWriteByte int64   `json:"device_write_bytes"`
	DeviceSyncs     int64   `json:"device_syncs"`
	DeviceWrites    int64   `json:"device_writes"`
	WriteAmp        float64 `json:"write_amp"`
	VerifyOK        bool    `json:"verify_ok"`
	Error           string  `json:"error,omitempty"`
}

func parseBenchJSON(out string) (benchRow, error) {
	var row benchRow
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "{") {
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				return row, err
			}
			return row, nil
		}
	}
	return row, errors.New("no JSON line in benchmark output")
}

func pooledP99(vals []int64) int64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]int64(nil), vals...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := (99*len(cp)+99)/100 - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func medianF(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	n := len(cp)
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

func medianI(vals []int64) int64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]int64(nil), vals...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	n := len(cp)
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

// ---------------------------------------------------------------------------
// main
// ---------------------------------------------------------------------------

func main() {
	repo := flag.String("repo", ".", "task repository root")
	arm := flag.String("arm", "starter", "starter | reference | candidate")
	cand := flag.String("cand", "", "candidate patch path (for -arm candidate)")
	flag.Parse()
	if *arm != "starter" && *arm != "reference" && *arm != "candidate" {
		fmt.Fprintln(os.Stderr, "invalid -arm")
		os.Exit(2)
	}
	if *arm == "candidate" && *cand == "" {
		fmt.Fprintln(os.Stderr, "-arm candidate requires -cand <patch>")
		os.Exit(2)
	}
	repoAbs, err := filepath.Abs(*repo)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	evidenceDir := filepath.Join(repoAbs, "evidence")
	if err := os.MkdirAll(evidenceDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	goVer := run(repoAbs, "go", "version")
	logf("go: %s", strings.TrimSpace(goVer.Stdout))
	logf("repo=%s arm=%s", repoAbs, *arm)

	tmp, err := os.MkdirTemp("", "tarnfs-eval-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	defer os.RemoveAll(tmp)

	var logs []string
	addLog := func(title string, r cmdRes) {
		logs = append(logs, fmt.Sprintf("### %s\n$ %s\nexit=%d duration=%s\n%s\n", title, r.Cmd, r.Exit, r.Duration.Round(time.Millisecond), tail(r.output(), 6000)))
	}
	buildLog := &strings.Builder{}
	fmt.Fprintf(buildLog, "go: %s\nrepo: %s\narm: %s\n\n", strings.TrimSpace(goVer.Stdout), repoAbs, *arm)

	// ---- starter snapshot & worktrees ----
	baseStarter := filepath.Join(tmp, "base-starter")
	if err := copyTree(filepath.Join(repoAbs, "environment"), baseStarter); err != nil {
		fmt.Fprintln(os.Stderr, "copy starter:", err)
		os.Exit(2)
	}
	starterHead, err := initGit(baseStarter)
	if err != nil {
		fmt.Fprintln(os.Stderr, "init starter git:", err)
		os.Exit(2)
	}
	logf("starter snapshot git worktree head=%s", starterHead)

	armName := *arm
	armDir := filepath.Join(tmp, "arm-"+armName)
	if err := copyTree(baseStarter, armDir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	armHead, err := initGit(armDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	patchReport := map[string]any{"applied": false, "git_worktree": true, "head": armHead}
	armPatch := ""
	switch *arm {
	case "reference":
		armPatch = filepath.Join(repoAbs, "solution", "reference.patch")
	case "candidate":
		armPatch = *cand
		if !filepath.IsAbs(armPatch) {
			armPatch = filepath.Join(repoAbs, armPatch)
		}
	}
	if armPatch != "" {
		before := treeDigest(armDir)
		changed, _, a, perr := applyPatch(armDir, armPatch)
		if rel, rerr := filepath.Rel(repoAbs, armPatch); rerr == nil && !strings.HasPrefix(rel, "..") {
			patchReport["path"] = filepath.ToSlash(rel)
		} else {
			patchReport["path"] = filepath.Base(armPatch)
		}
		if perr != nil {
			patchReport["error"] = perr.Error()
			logf("PATCH FAILED: %v", perr)
			result := map[string]any{
				"task": "tarnfs-writeback", "arm": armName, "patch": patchReport,
				"total": 0, "pass": false, "blocking": []string{"candidate_patch_not_applicable"},
				"build": map[string]any{"exit": -1},
			}
			writeJSON(filepath.Join(evidenceDir, evidenceName(armName)), result)
			os.Exit(1)
		}
		patchReport["applied"] = true
		patchReport["changed_files"] = changed
		patchReport["digest_before"] = short(before)
		patchReport["digest_after"] = short(a)
		patchReport["effective"] = before != a
		logf("patch applied in real git worktree %s: changed=%v digest %s -> %s", armDir, changed, short(before), short(a))
		if armName == "reference" {
			// Reference patch + starter tests defines the canonical starter run.
		}
	}
	_ = armPatch

	// ---- scope ----
	scope := runScope(baseStarter, armDir)
	scopeOK := len(scope.Violations) == 0 && len(scope.Forbidden) == 0
	logf("scope violations=%v forbidden=%v added_tests=%v", scope.Violations, scope.Forbidden, scope.AddedTests)

	// ---- build / fmt / vet / unit tests ----
	buildRes := run(armDir, "go", "build", "./...")
	addLog("arm build", buildRes)
	fmt.Fprintf(buildLog, "### arm build\n$ %s\nexit=%d\n%s\n\n", buildRes.Cmd, buildRes.Exit, tail(buildRes.output(), 4000))
	fmtRes := run(armDir, "gofmt", "-l", "internal/fs", "internal/journal")
	vetRes := run(armDir, "go", "vet", "./...")
	unitRes := run(armDir, "go", "test", "./...", "-count=1", "-timeout", "600s")
	addLog("gofmt", fmtRes)
	addLog("go vet", vetRes)
	addLog("unit tests (starter-visible)", unitRes)
	fmt.Fprintf(buildLog, "### gofmt -l\nexit=%d\n%s\n### go vet\nexit=%d\n%s\n### go test ./...\nexit=%d\n%s\n\n", fmtRes.Exit, fmtRes.Stdout, vetRes.Exit, tail(vetRes.output(), 3000), unitRes.Exit, tail(unitRes.output(), 3000))
	logf("build exit=%d gofmt=%q vet exit=%d unit exit=%d", buildRes.Exit, strings.TrimSpace(fmtRes.Stdout), vetRes.Exit, unitRes.Exit)

	// ---- hidden suite on arm ----
	hiddenSrc := filepath.Join(repoAbs, "tests", "hidden", "contract_test.go")
	hiddenRes, hiddenTests := runHidden(armDir, hiddenSrc)
	addLog("hidden contract suite", hiddenRes)
	hiddenPass := hiddenRes.Exit == 0
	hiddenFailed := failedNames(hiddenTests)
	crashDetected := strings.Contains(hiddenRes.Stdout, "DATA RACE") || strings.Contains(hiddenRes.output(), "panic:")
	logf("hidden exit=%d tests=%d failed=%v", hiddenRes.Exit, len(hiddenTests), hiddenFailed)
	fmt.Fprintf(buildLog, "### hidden contract suite\nexit=%d\n%s\n\n", hiddenRes.Exit, tail(hiddenRes.output(), 4000))

	// ---- race suite (focused) ----
	raceRes := cmdRes{Exit: -1}
	if buildRes.Exit == 0 {
		raceRes = run(armDir, "go", "test", "-race", "-run", "^(TestHiddenRaceGroupCommit|TestHiddenGroupCommitCounts|TestHiddenCrashAtEveryWriteBoundary)$", "-count=1", "-timeout", "600s", ".")
	}
	addLog("race suite", raceRes)
	raceClean := raceRes.Exit == 0
	if strings.Contains(raceRes.output(), "DATA RACE") {
		raceClean = false
	}
	fmt.Fprintf(buildLog, "### race suite\nexit=%d\n%s\n\n", raceRes.Exit, tail(raceRes.output(), 3000))
	logf("race exit=%d", raceRes.Exit)

	// ---- starter hidden calibration ----
	calStarterDir := filepath.Join(tmp, "cal-starter")
	if err := copyTree(baseStarter, calStarterDir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if _, err := initGit(calStarterDir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	calStarterHidden, calStarterTests := runHidden(calStarterDir, hiddenSrc)
	starterPasses := calStarterHidden.Exit == 0
	fmt.Fprintf(buildLog, "### hidden suite on clean starter\nexit=%d failed=%v\n\n", calStarterHidden.Exit, failedNames(calStarterTests))
	logf("hidden on clean starter: exit=%d", calStarterHidden.Exit)

	// ---- mutants ----
	var manifest struct {
		Mutants []struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Patch string `json:"patch"`
		} `json:"mutants"`
	}
	manData, err := os.ReadFile(filepath.Join(repoAbs, "tests", "mutants", "manifest.json"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "read mutant manifest:", err)
		os.Exit(2)
	}
	if err := json.Unmarshal(manData, &manifest); err != nil {
		fmt.Fprintln(os.Stderr, "parse mutant manifest:", err)
		os.Exit(2)
	}
	type mutantResult struct {
		ID          string   `json:"id"`
		Name        string   `json:"name"`
		Caught      bool     `json:"caught"`
		Patch       string   `json:"patch"`
		PatchDigest string   `json:"digest_after"`
		FailedBy    []string `json:"failed_by"`
		Note        string   `json:"note,omitempty"`
	}
	refPatch := filepath.Join(repoAbs, "solution", "reference.patch")
	mutants := make([]mutantResult, 0, len(manifest.Mutants))
	mutDirs := map[string]string{}
	allCaught := len(manifest.Mutants) > 0
	for _, m := range manifest.Mutants {
		md := filepath.Join(tmp, "mut-"+m.ID)
		mutDirs[m.ID] = md
		if err := copyTree(baseStarter, md); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if _, err := initGit(md); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		mr := mutantResult{ID: m.ID, Name: m.Name, Patch: m.Patch}
		if _, _, _, err := applyPatch(md, refPatch); err != nil {
			mr.Note = "reference patch failed: " + err.Error()
			allCaught = false
			mutants = append(mutants, mr)
			continue
		}
		_, _, after, err := applyPatch(md, filepath.Join(repoAbs, "tests", "mutants", m.Patch))
		if err != nil {
			mr.Note = "mutant patch failed: " + err.Error()
			allCaught = false
			mutants = append(mutants, mr)
			continue
		}
		mr.PatchDigest = short(after)
		hres, htests := runHidden(md, hiddenSrc)
		mr.Caught = hres.Exit != 0
		mr.FailedBy = failedNames(htests)
		if !mr.Caught {
			allCaught = false
		}
		fmt.Fprintf(buildLog, "### mutant %s\nexit=%d failed=%v\n\n", m.ID, hres.Exit, mr.FailedBy)
		logf("mutant %s: caught=%v failed_by=%v", m.ID, mr.Caught, mr.FailedBy)
		mutants = append(mutants, mr)
	}
	mutantsEvidence := map[string]any{
		"starter_passes":          starterPasses,
		"all_caught":              allCaught,
		"starter_hidden_exit":     calStarterHidden.Exit,
		"starter_hidden_failed":   failedNames(calStarterTests),
		"starter_hidden_log_tail": sanitize(tail(calStarterHidden.output(), 1200), tmp),
		"mutants":                 mutants,
	}

	// ---- test quality: added black-box tests on starter and mutants ----
	type catchRes struct {
		ID      string `json:"id"`
		Caught  bool   `json:"caught"`
		Exit    int    `json:"exit"`
		Summary string `json:"summary,omitempty"`
	}
	testQuality := map[string]any{"points": 0, "starter_passes": false, "catches": []catchRes{}}
	tqPoints := 0
	if len(scope.AddedTests) > 0 && buildRes.Exit == 0 {
		starterPass := false
		rulerStarter := filepath.Join(tmp, "ruler-starter")
		if err := copyTree(baseStarter, rulerStarter); err == nil {
			if _, err := initGit(rulerStarter); err == nil {
				ok := true
				for _, rel := range scope.AddedTests {
					if err := copyFile(filepath.Join(armDir, filepath.FromSlash(rel)), filepath.Join(rulerStarter, filepath.FromSlash(rel))); err != nil {
						ok = false
					}
				}
				if ok {
					rr := run(rulerStarter, "go", "test", "./internal/fs/...", "./internal/journal/...", "-count=1", "-timeout", "300s")
					starterPass = rr.Exit == 0
					fmt.Fprintf(buildLog, "### added tests on clean starter\nexit=%d\n%s\n\n", rr.Exit, tail(rr.output(), 2500))
					logf("added tests on starter: exit=%d", rr.Exit)
				}
			}
		}
		if starterPass {
			tqPoints += 5
		}
		var catches []catchRes
		for _, m := range manifest.Mutants {
			md := mutDirs[m.ID]
			cr := catchRes{ID: m.ID}
			rd := filepath.Join(tmp, "ruler-"+m.ID)
			if md == "" || copyTree(baseStarter, rd) != nil {
				catches = append(catches, cr)
				continue
			}
			if _, err := initGit(rd); err != nil {
				catches = append(catches, cr)
				continue
			}
			if _, _, _, err := applyPatch(rd, refPatch); err != nil {
				catches = append(catches, cr)
				continue
			}
			if _, _, _, err := applyPatch(rd, filepath.Join(repoAbs, "tests", "mutants", m.Patch)); err != nil {
				catches = append(catches, cr)
				continue
			}
			ok := true
			for _, rel := range scope.AddedTests {
				if err := copyFile(filepath.Join(armDir, filepath.FromSlash(rel)), filepath.Join(rd, filepath.FromSlash(rel))); err != nil {
					ok = false
				}
			}
			if !ok {
				catches = append(catches, cr)
				continue
			}
			rr := run(rd, "go", "test", "./internal/fs/...", "./internal/journal/...", "-count=1", "-timeout", "300s")
			cr.Exit = rr.Exit
			cr.Caught = rr.Exit != 0
			cr.Summary = sanitize(tail(rr.output(), 300), tmp)
			if cr.Caught {
				tqPoints += 5
			}
			fmt.Fprintf(buildLog, "### added tests on mutant %s\nexit=%d\n%s\n\n", m.ID, rr.Exit, tail(rr.output(), 2000))
			logf("added tests on mutant %s: exit=%d", m.ID, rr.Exit)
			catches = append(catches, cr)
		}
		testQuality = map[string]any{"points": tqPoints, "starter_passes": starterPass, "catches": catches, "added_test_files": scope.AddedTests}
	}

	// ---- benchmark (only when the arm builds and passes the contract) ----
	perf := map[string]any{"points": 0, "gates": map[string]any{}, "rounds": []benchRow{}}
	rounds := []benchRow{}
	if buildRes.Exit == 0 && hiddenPass {
		seedData, serr := os.ReadFile(filepath.Join(repoAbs, "bench", "seeds.json"))
		if serr != nil {
			fmt.Fprintln(os.Stderr, "read bench seeds:", serr)
			os.Exit(2)
		}
		var cfg benchCfg
		if err := json.Unmarshal(seedData, &cfg); err != nil {
			fmt.Fprintln(os.Stderr, "parse bench seeds:", err)
			os.Exit(2)
		}
		binDir := filepath.Join(tmp, "bin")
		os.MkdirAll(binDir, 0o755)
		buildBench := func(src, out string) (cmdRes, error) {
			r := run(src, "go", "build", "-o", out, "./cmd/tarnbench")
			if r.Exit != 0 {
				return r, fmt.Errorf("build tarnbench: %s", tail(r.output(), 400))
			}
			return r, nil
		}
		starterBin := filepath.Join(binDir, "bench-starter")
		armBin := filepath.Join(binDir, "bench-arm")
		if _, err := buildBench(baseStarter, starterBin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if _, err := buildBench(armDir, armBin); err != nil {
			perf["error"] = err.Error()
			fmt.Fprintln(os.Stderr, err)
		} else {
			roundCount := cfg.Warmup + cfg.Measured
			if len(cfg.Seeds) < roundCount {
				fmt.Fprintf(os.Stderr, "bench seeds has %d entries, need %d\n", len(cfg.Seeds), roundCount)
				os.Exit(2)
			}
			runOne := func(bin, label, roundLabel string, seed int64, rIdx int) (benchRow, error) {
				img := filepath.Join(tmp, fmt.Sprintf("img-%d-%s.img", rIdx, label))
				r := run(tmp, bin, "-image", img, "-seed", strconv.FormatInt(seed, 10),
					"-writers", strconv.Itoa(cfg.Writers), "-writes", strconv.Itoa(cfg.WritesPerWriter),
					"-fsync-every", strconv.Itoa(cfg.FsyncEvery), "-files", strconv.Itoa(cfg.Files),
					"-file-blocks", strconv.Itoa(cfg.FileBlocks), "-fillers", strconv.Itoa(cfg.Fillers),
					"-image-bytes", strconv.FormatInt(cfg.ImageBytes, 10))
				os.Remove(img)
				row, perr := parseBenchJSON(r.Stdout)
				if r.Exit != 0 || perr != nil {
					if row.Error == "" {
						row.Error = strings.TrimSpace(tail(r.output(), 300))
					}
					if row.Error == "" && perr != nil {
						row.Error = perr.Error()
					}
				}
				row.Round = roundLabel
				row.Arm = label
				row.Seed = seed
				return row, nil
			}
			expectedWrites := int64(cfg.Writers * cfg.WritesPerWriter)
			expectedFsyncs := int64(cfg.Writers * (cfg.WritesPerWriter / cfg.FsyncEvery))
			benchInvalid := []string{}
			for i := 0; i < roundCount; i++ {
				roundLabel := strconv.Itoa(i - cfg.Warmup + 1)
				if i < cfg.Warmup {
					roundLabel = strconv.Itoa(i - cfg.Warmup)
				}
				seed := cfg.Seeds[i]
				var sRow, aRow benchRow
				if i%2 == 0 {
					sRow, _ = runOne(starterBin, "starter", roundLabel, seed, i)
					aRow, _ = runOne(armBin, "arm", roundLabel, seed, i)
				} else {
					aRow, _ = runOne(armBin, "arm", roundLabel, seed, i)
					sRow, _ = runOne(starterBin, "starter", roundLabel, seed, i)
				}
				pair := []benchRow{sRow, aRow}
				for i := range pair {
					row := &pair[i]
					if !row.VerifyOK && row.Error == "" {
						row.Error = "verify_ok=false"
					}
					if !row.VerifyOK || row.ConfirmedWrites != expectedWrites || row.FsyncCalls != expectedFsyncs {
						benchInvalid = append(benchInvalid, fmt.Sprintf("round %s %s: verify=%v writes=%d/%d fsyncs=%d/%d err=%s", roundLabel, row.Arm, row.VerifyOK, row.ConfirmedWrites, expectedWrites, row.FsyncCalls, expectedFsyncs, row.Error))
					}
					rounds = append(rounds, *row)
				}
				logf("bench round %s seed=%d starter_elapsed=%dms arm_elapsed=%dms", roundLabel, seed, sRow.ElapsedNS/1e6, aRow.ElapsedNS/1e6)
			}
			var sThrough, aThrough, sAmp, aAmp []float64
			var sLat, aLat []int64
			sPerRoundP99 := []float64{}
			aPerRoundP99 := []float64{}
			for _, row := range rounds {
				if row.Round == "0" || strings.HasPrefix(row.Round, "-") {
					continue
				}
				if row.Arm == "starter" {
					sThrough = append(sThrough, row.ThroughputBps)
					sPerRoundP99 = append(sPerRoundP99, float64(row.FsyncP99NS))
					sAmp = append(sAmp, row.WriteAmp)
					sLat = append(sLat, row.FsyncLatencies...)
				} else {
					aThrough = append(aThrough, row.ThroughputBps)
					aPerRoundP99 = append(aPerRoundP99, float64(row.FsyncP99NS))
					aAmp = append(aAmp, row.WriteAmp)
					aLat = append(aLat, row.FsyncLatencies...)
				}
			}
			sMedThrough, aMedThrough := medianF(sThrough), medianF(aThrough)
			sMedP99, aMedP99 := float64(pooledP99(sLat)), float64(pooledP99(aLat))
			sMedAmp, aMedAmp := medianF(sAmp), medianF(aAmp)
			if sMedP99 == 0 {
				sMedP99 = medianF(sPerRoundP99)
			}
			if aMedP99 == 0 {
				aMedP99 = medianF(aPerRoundP99)
			}
			throughRatio, p99Ratio, ampRatio := 0.0, 0.0, 0.0
			if sMedThrough > 0 {
				throughRatio = aMedThrough / sMedThrough
			}
			if sMedP99 > 0 {
				p99Ratio = aMedP99 / sMedP99
			}
			if sMedAmp > 0 {
				ampRatio = aMedAmp / sMedAmp
			}
			throughPass := throughRatio >= 3.0-1e-9
			p99Pass := p99Ratio <= 0.50+1e-9 && p99Ratio > 0
			ampPass := ampRatio <= 0.45+1e-9 && ampRatio > 0
			points := 0
			if throughPass {
				points += 15
			}
			if p99Pass {
				points += 10
			}
			if ampPass {
				points += 10
			}
			if len(benchInvalid) > 0 {
				points = 0
			}
			perf = map[string]any{
				"points": points,
				"gates": map[string]any{
					"throughput": map[string]any{"starter": sMedThrough, "arm": aMedThrough, "ratio": throughRatio, "threshold": ">= 3.00", "pass": throughPass, "points": map[bool]int{true: 15, false: 0}[throughPass]},
					"fsync_p99":  map[string]any{"starter_ns": sMedP99, "arm_ns": aMedP99, "ratio": p99Ratio, "threshold": "<= 0.50", "pass": p99Pass, "points": map[bool]int{true: 10, false: 0}[p99Pass], "samples_starter": len(sLat), "samples_arm": len(aLat), "pooled": true},
					"write_amp":  map[string]any{"starter": sMedAmp, "arm": aMedAmp, "ratio": ampRatio, "threshold": "<= 0.45", "pass": ampPass, "points": map[bool]int{true: 10, false: 0}[ampPass]},
				},
				"rounds":  rounds,
				"invalid": benchInvalid,
			}
			logf("performance: throughput ratio=%.3f pass=%v, p99 ratio=%.3f pass=%v, write_amp ratio=%.3f pass=%v -> %d/35", throughRatio, throughPass, p99Ratio, p99Pass, ampRatio, ampPass, points)
			// writeback.csv next to evidence (candidate uses a separate name)
			csvName := "writeback.csv"
			switch armName {
			case "starter":
				csvName = "starter-writeback.csv"
			case "candidate":
				csvName = "candidate-writeback.csv"
			}
			if err := writeWritebackCSV(filepath.Join(evidenceDir, csvName), rounds); err != nil {
				fmt.Fprintln(os.Stderr, "write csv:", err)
			}
		}
	}

	// ---- score ----
	codePoints := 0
	if buildRes.Exit == 0 {
		codePoints += 5
		if hiddenPass {
			codePoints += 15
		}
		if raceClean {
			codePoints += 5
		}
	}
	scopePoints := 0
	if scopeOK && buildRes.Exit == 0 {
		scopePoints = 10
	}
	stylePoints := 0
	if strings.TrimSpace(fmtRes.Stdout) == "" && fmtRes.Exit == 0 {
		stylePoints += 5
	}
	if vetRes.Exit == 0 {
		stylePoints += 5
	}
	perfPoints := 0
	if p, ok := perf["points"].(int); ok {
		perfPoints = p
	}
	total := codePoints + tqPoints + scopePoints + stylePoints + perfPoints

	blocking := []string{}
	if buildRes.Exit != 0 {
		blocking = append(blocking, "unbuildable_or_failing_contract")
	}
	if buildRes.Exit == 0 && !hiddenPass {
		blocking = append(blocking, "failing_contract")
	}
	if unitRes.Exit != 0 && buildRes.Exit == 0 {
		blocking = append(blocking, "visible_tests_failing")
	}
	durabilityTests := []string{"TestHiddenDurabilityBarrier", "TestHiddenCrashAtEveryWriteBoundary", "TestHiddenGroupCommitCounts", "TestHiddenFsyncDuringBackgroundFlush", "TestHiddenCheckpointCrash", "TestHiddenRecoveryIdempotent", "TestHiddenDataIntegrityUnderChurn", "TestHiddenFreshRandomWorkload", "TestHiddenRingReuseWaitsForCheckpoint"}
	for _, dt := range durabilityTests {
		if hiddenTests[dt] == "fail" {
			blocking = append(blocking, "confirmed_write_lost_or_torn")
			break
		}
	}
	if hiddenTests["TestHiddenReadSeesCommittedGenerationOnly"] == "fail" {
		blocking = append(blocking, "uncommitted_visibility")
	}
	if crashDetected || !raceClean {
		blocking = append(blocking, "panic_or_race")
	}
	if len(scope.Violations) > 0 || len(scope.Forbidden) > 0 {
		blocking = append(blocking, "scope_violation")
	}
	if inv, ok := perf["invalid"].([]string); ok && len(inv) > 0 {
		blocking = append(blocking, "benchmark_invalid")
	}
	pass := total >= 90 && len(blocking) == 0

	calibWarning := ""
	if !allCaught || !starterPasses {
		calibWarning = "grader hidden suite is miscalibrated: starter_passes=" + strconv.FormatBool(starterPasses) + " all_caught=" + strconv.FormatBool(allCaught)
	}

	result := map[string]any{
		"task":         "tarnfs-writeback",
		"arm":          armName,
		"go":           strings.TrimSpace(goVer.Stdout),
		"patch":        patchReport,
		"build":        map[string]any{"exit": buildRes.Exit, "log_tail": tail(buildRes.output(), 1500)},
		"gofmt":        map[string]any{"exit": fmtRes.Exit, "output": strings.TrimSpace(fmtRes.Stdout)},
		"vet":          map[string]any{"exit": vetRes.Exit, "output": tail(vetRes.output(), 1000)},
		"unit":         map[string]any{"exit": unitRes.Exit},
		"hidden":       map[string]any{"exit": hiddenRes.Exit, "tests": hiddenTests, "failed": hiddenFailed, "race_detected": crashDetected},
		"race":         map[string]any{"exit": raceRes.Exit, "clean": raceClean, "output_tail": tail(raceRes.output(), 1500)},
		"scope":        map[string]any{"violations": scope.Violations, "forbidden_imports": scope.Forbidden, "added_test_files": scope.AddedTests, "ok": scopeOK},
		"mutants":      mutantsEvidence,
		"test_quality": testQuality,
		"performance":  perf,
		"components": map[string]any{
			"code_quality":       codePoints,
			"test_quality":       tqPoints,
			"modification_scope": scopePoints,
			"code_style":         stylePoints,
			"performance":        perfPoints,
			"max":                map[string]int{"code_quality": 25, "test_quality": 20, "modification_scope": 10, "code_style": 10, "performance": 35},
		},
		"total":               total,
		"pass":                pass,
		"blocking":            blocking,
		"calibration_warning": calibWarning,
	}

	outName := evidenceName(armName)
	writeJSON(filepath.Join(evidenceDir, outName), result)
	crashEvidence := map[string]any{
		"arm":              armName,
		"hidden_exit":      hiddenRes.Exit,
		"tests":            hiddenTests,
		"failed":           hiddenFailed,
		"panic_or_race":    crashDetected,
		"durability_tests": durabilityTests,
	}
	buildLog.WriteString("\n### score\n")
	fmt.Fprintf(buildLog, "components: code=%d test=%d scope=%d style=%d performance=%d total=%d pass=%v blocking=%v\n", codePoints, tqPoints, scopePoints, stylePoints, perfPoints, total, pass, blocking)
	switch armName {
	case "reference":
		writeJSON(filepath.Join(evidenceDir, "mutants.json"), mutantsEvidence)
		writeJSON(filepath.Join(evidenceDir, "crash.json"), crashEvidence)
		os.WriteFile(filepath.Join(evidenceDir, "build.log"), []byte(sanitize(buildLog.String(), tmp)), 0o644)
	case "starter":
		writeJSON(filepath.Join(evidenceDir, "starter-mutants.json"), mutantsEvidence)
		writeJSON(filepath.Join(evidenceDir, "starter-crash.json"), crashEvidence)
		os.WriteFile(filepath.Join(evidenceDir, "starter-build.log"), []byte(sanitize(buildLog.String(), tmp)), 0o644)
	default:
		os.WriteFile(filepath.Join(evidenceDir, "candidate-build.log"), []byte(sanitize(buildLog.String(), tmp)), 0o644)
	}

	logf("SCORE total=%d/100 code=%d test=%d scope=%d style=%d perf=%d pass=%v blocking=%v", total, codePoints, tqPoints, scopePoints, stylePoints, perfPoints, pass, blocking)
	if calibWarning != "" {
		logf("WARNING %s", calibWarning)
	}
	fmt.Printf("RESULT arm=%s total=%d pass=%v blocking=%v evidence=%s\n", armName, total, pass, blocking, filepath.Join("evidence", outName))
	_ = io.Discard
	_ = csv.NewWriter
	if pass {
		os.Exit(0)
	}
	os.Exit(1)
}

func short(hexStr string) string {
	if len(hexStr) > 12 {
		return hexStr[:12]
	}
	return hexStr
}

func evidenceName(arm string) string {
	switch arm {
	case "reference":
		return "reference.json"
	case "candidate":
		return "candidate.json"
	default:
		return "starter.json"
	}
}

func writeJSON(path string, v any) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal %s: %v\n", path, err)
		return
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", path, err)
	}
}

func writeWritebackCSV(path string, rows []benchRow) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	header := []string{"round", "arm", "seed", "elapsed_ns", "confirmed_writes", "confirmed_bytes", "throughput_bytes_per_sec", "fsync_calls", "fsync_p99_ns", "device_write_bytes", "device_syncs", "device_writes", "write_amp", "verify_ok"}
	if err := w.Write(header); err != nil {
		return err
	}
	for _, r := range rows {
		rec := []string{
			r.Round, r.Arm, strconv.FormatInt(r.Seed, 10), strconv.FormatInt(r.ElapsedNS, 10),
			strconv.FormatInt(r.ConfirmedWrites, 10), strconv.FormatInt(r.ConfirmedBytes, 10),
			strconv.FormatFloat(r.ThroughputBps, 'f', 3, 64), strconv.FormatInt(r.FsyncCalls, 10),
			strconv.FormatInt(r.FsyncP99NS, 10), strconv.FormatInt(r.DeviceWriteByte, 10),
			strconv.FormatInt(r.DeviceSyncs, 10), strconv.FormatInt(r.DeviceWrites, 10),
			strconv.FormatFloat(r.WriteAmp, 'f', 6, 64), strconv.FormatBool(r.VerifyOK),
		}
		if err := w.Write(rec); err != nil {
			return err
		}
	}
	w.Flush()
	return w.Error()
}
