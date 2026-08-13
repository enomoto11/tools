// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package grpcnavmanual is a throwaway harness that runs a definition query
// against a real repository on disk, to check the gRPC navigation feature
// end to end. It is not part of the test suite: run it explicitly with
//
//	go test ./internal/test/grpcnavmanual -run TestManual -repo=/path/to/repo \
//	    -file=relative/path.go -line=25 -symbol=Method -v
package grpcnavmanual

import (
	"context"
	"flag"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/lsprpc"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/test/integration"
	"golang.org/x/tools/gopls/internal/test/integration/fake"
	"golang.org/x/tools/internal/jsonrpc2"
	"golang.org/x/tools/internal/jsonrpc2/servertest"
)

var (
	repo     = flag.String("repo", "", "directory of the repository to query")
	file     = flag.String("file", "", "file to query, relative to -repo")
	line     = flag.Int("line", 0, "1-based line of the query")
	symbol   = flag.String("symbol", "", "the identifier on that line to query")
	dirs     = flag.String("dirs", "", "comma-separated grpcImplementationDirs")
	svcs     = flag.String("services", "", "comma-separated grpcServices")
	off      = flag.Bool("off", false, "leave grpcNavigation off (baseline)")
	mode     = flag.String("mode", "def", `"def" or "impl"`)
	repeat   = flag.Int("reps", 1, "number of warm repetitions")
	deadline = flag.Duration("deadline", 15*time.Minute, "overall deadline")
)

func TestManual(t *testing.T) {
	if *repo == "" {
		t.Skip("-repo not set")
	}

	settings := map[string]any{}
	if !*off {
		settings["grpcNavigation"] = "serverImplementation"
		if *dirs != "" {
			settings["grpcImplementationDirs"] = strings.Split(*dirs, ",")
		}
		if *svcs != "" {
			settings["grpcServices"] = strings.Split(*svcs, ",")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), *deadline)
	defer cancel()

	sandbox, err := fake.NewSandbox(&fake.SandboxConfig{Workdir: *repo, GOPROXY: "off"})
	if err != nil {
		t.Fatal(err)
	}
	defer sandbox.Close()

	ss := lsprpc.NewStreamServer(cache.New(nil), false, nil)
	ts := servertest.NewPipeServer(ss, jsonrpc2.NewRawStream)
	awaiter := integration.NewAwaiter(sandbox.Workdir)
	// Use the ambient module cache: the sandbox's own GOPATH is empty, which
	// would leave every dependency (including google.golang.org/grpc)
	// unresolved, and hence every type that mentions it invalid.
	goEnv := map[string]string{}
	for _, v := range []string{"GOPATH", "GOMODCACHE", "GOPRIVATE", "GONOSUMCHECK", "GONOSUMDB", "GOPROXY", "GOSUMDB", "GOPRIVATE"} {
		if out, err := exec.Command("go", "env", v).Output(); err == nil {
			if val := strings.TrimSpace(string(out)); val != "" {
				goEnv[v] = val
			}
		}
	}
	t.Logf("go env overrides: %v", goEnv)
	editor, err := fake.NewEditor(sandbox, fake.EditorConfig{Settings: settings, Env: goEnv}).Connect(ctx, ts, awaiter.Hooks())
	if err != nil {
		t.Fatal(err)
	}
	env := &integration.Env{TB: t, Ctx: ctx, Editor: editor, Sandbox: sandbox, Awaiter: awaiter}

	start := time.Now()
	env.Await(integration.InitialWorkspaceLoad)
	t.Logf("initial workspace load: %v", time.Since(start))

	env.OpenFile(*file)
	loc := exactLocation(t, env, *file, *line, *symbol)
	t.Logf("querying %s:%d:%d", *file, loc.Range.Start.Line+1, loc.Range.Start.Character+1)

	query := env.Editor.Definitions
	if *mode == "impl" {
		query = env.Editor.Implementations
	}

	start = time.Now()
	locs, err := query(ctx, loc)
	if err != nil {
		t.Fatalf("%s failed: %v", *mode, err)
	}
	t.Logf("%s: %v, %d location(s):", *mode, time.Since(start), len(locs))
	for i, l := range locs {
		t.Logf("  [%d] %s:%d", i, sandbox.Workdir.URIToPath(l.URI), l.Range.Start.Line+1)
	}

	// Repeat, to show the cost once the caches are warm.
	for i := range *repeat {
		start = time.Now()
		if _, err := query(ctx, loc); err != nil {
			t.Fatalf("%s failed: %v", *mode, err)
		}
		t.Logf("%s (warm %d): %v", *mode, i+1, time.Since(start))
	}
}

// exactLocation returns the location of symbol on the given 1-based line of
// the named file.
func exactLocation(t *testing.T, env *integration.Env, file string, line int, symbol string) protocol.Location {
	lines := strings.Split(env.BufferText(file), "\n")
	if line < 1 || line > len(lines) {
		t.Fatalf("line %d out of range for %s (%d lines)", line, file, len(lines))
	}
	col := strings.Index(lines[line-1], symbol)
	if col < 0 {
		t.Fatalf("line %d of %s does not contain %q:\n%s", line, file, symbol, lines[line-1])
	}
	// The LSP counts UTF-16 code units; the generated files we query are ASCII
	// up to the symbol, so the byte offset will do.
	start := protocol.Position{Line: uint32(line - 1), Character: uint32(col)}
	end := protocol.Position{Line: uint32(line - 1), Character: uint32(col + len(symbol))}
	return protocol.Location{
		URI:   env.Sandbox.Workdir.URI(file),
		Range: protocol.Range{Start: start, End: end},
	}
}
