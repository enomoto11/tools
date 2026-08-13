// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package golang

// This file implements navigation from a method of a gRPC client interface to
// the server-side implementations of the corresponding service method.
//
// It is invoked by [Definition] from the general case (an identifier denoting
// an object), immediately before the query falls back to [ObjectLocation]; see
// definition.go. The feature is off by default, and controlled by the
// grpcNavigation setting.
//
// The mapping from the client side to the server side is derived from the
// grpc.ServiceDesc variable that protoc-gen-go-grpc generates alongside each
// pair of XxxClient/XxxServer interfaces:
//
//	var Greeter_ServiceDesc = grpc.ServiceDesc{
//		ServiceName: "helloworld.Greeter",
//		HandlerType: (*GreeterServer)(nil),
//		Methods:     []grpc.MethodDesc{{MethodName: "SayHello", ...}},
//		Streams:     []grpc.StreamDesc{{StreamName: "Chat", ...}},
//	}
//
// The HandlerType field names the server interface as a type, so no naming
// convention needs to be guessed; and since the descriptor is generated into
// the same package as both interfaces, the correspondence is resolved using
// only the type information of that one package. Given the server interface,
// the search for its implementations reuses the existing global method-set
// index; see [implementationsForObject].
//
// Everything in this file is best effort: any unexpected shape of the
// generated code, or any failure of the search, results in (nil, nil) so that
// definition behaves exactly as it did before. The only error ever returned is
// a cancellation of ctx.

import (
	"context"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path"
	"slices"
	"strings"
	"sync"

	"golang.org/x/telemetry/counter"
	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/cache/methodsets"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/gopls/internal/util/safetoken"
	"golang.org/x/tools/internal/event"
)

// grpcPkgPath is the import path of the package declaring ServiceDesc.
const grpcPkgPath = "google.golang.org/grpc"

// Counters for evaluating the gRPC navigation feature. They are incremented
// only when the feature is enabled.
var (
	countGRPCNavHit         = counter.New("gopls/grpcnav:hit")
	countGRPCNavMissNotGRPC = counter.New("gopls/grpcnav:miss-not-grpc")
	countGRPCNavMissNoImpl  = counter.New("gopls/grpcnav:miss-no-impl")
	countGRPCNavSafetyValve = counter.New("gopls/grpcnav:fallback-safety-valve")
)

// A grpcTable records, for a single package of generated code, the gRPC
// services it describes.
type grpcTable struct {
	// byClientMethod maps a method of a client interface to the corresponding
	// method of the server interface. It is the only map consulted on the
	// definition hot path.
	byClientMethod map[*types.Func]grpcBinding

	// services holds every service of the package, including those whose
	// client interface could not be identified. It is used to recover a
	// binding by name when object identity fails (see [grpcTable.binding]).
	services []*grpcService
}

// A grpcService describes one gRPC service of a package of generated code.
type grpcService struct {
	fullName    string                 // e.g. "helloworld.Greeter"; from ServiceDesc.ServiceName
	desc        *types.Var             // the grpc.ServiceDesc variable, for logging
	clientIface *types.Named           // e.g. GreeterClient; nil if not identified
	serverIface *types.Named           // e.g. GreeterServer; from ServiceDesc.HandlerType
	methods     map[string]bool        // RPC method name -> streaming
	serverMeths map[string]*types.Func // RPC method name -> method of serverIface
}

// A grpcBinding is one RPC method, viewed from the client side.
type grpcBinding struct {
	service      *grpcService
	serverMethod *types.Func // the method of service.serverIface
	methodName   string      // e.g. "SayHello"
	streaming    bool        // the method appears in ServiceDesc.Streams
}

// binding returns the binding for the client-interface method fn.
//
// It first tries object identity, which holds whenever fn was resolved in the
// same realm of types as the table's package. Otherwise it falls back to a
// search by (interface name, method name), which is enough to disambiguate
// because the client interfaces of a package of generated code have distinct
// names.
func (t *grpcTable) binding(fn *types.Func) (grpcBinding, bool) {
	if b, ok := t.byClientMethod[fn]; ok {
		return b, true
	}
	recv := fn.Signature().Recv()
	if recv == nil {
		return grpcBinding{}, false
	}
	named, ok := types.Unalias(recv.Type()).(*types.Named)
	if !ok {
		return grpcBinding{}, false
	}
	for _, svc := range t.services {
		if svc.clientIface == nil || svc.clientIface.Obj().Name() != named.Obj().Name() {
			continue
		}
		if server, ok := svc.serverMeths[fn.Name()]; ok {
			return grpcBinding{
				service:      svc,
				serverMethod: server,
				methodName:   fn.Name(),
				streaming:    svc.methods[fn.Name()],
			}, true
		}
	}
	return grpcBinding{}, false
}

// grpcTableKey is the key under which the grpcTable of a package is memoized;
// see [cache.Package.Memoize].
type grpcTableKey struct{}

// grpcTableFor returns the (memoized) gRPC service table of pkg.
func grpcTableFor(pkg *cache.Package) *grpcTable {
	return pkg.Memoize(grpcTableKey{}, func() any {
		return buildGRPCServiceTable(pkg)
	}).(*grpcTable)
}

// grpcServerImplementations reports the declarations of the methods that
// implement the gRPC service method denoted by obj, which must be a method of
// a client interface generated by protoc-gen-go-grpc. The position of obj must
// be described by fset.
//
// It returns (nil, nil) if obj is not such a method, if the feature is
// disabled, or if no implementation was found; the caller must then fall back
// to the ordinary definition behavior.
//
// The only error it returns is a cancellation of ctx: a failure to resolve the
// server implementations must never cause definition to fail.
func grpcServerImplementations(ctx context.Context, snapshot *cache.Snapshot, fset *token.FileSet, obj types.Object) ([]protocol.Location, error) {
	// Fast path: the feature is off by default, and the vast majority of
	// definition queries do not denote an interface method.
	if snapshot.Options().GrpcNavigation != settings.GrpcNavigationServerImplementation {
		return nil, nil
	}
	fn, ok := obj.(*types.Func)
	if !ok {
		return nil, nil
	}
	recv := fn.Signature().Recv()
	if recv == nil || !types.IsInterface(recv.Type()) {
		return nil, nil // not an interface method
	}
	if fn.Pkg() == nil || !fn.Pos().IsValid() {
		return nil, nil
	}

	ctx, done := event.Start(ctx, "golang.grpcServerImplementations")
	defer done()

	locs, err := grpcServerImplementationsUncounted(ctx, snapshot, fset, fn)
	if err != nil {
		return nil, err
	}
	if len(locs) > 0 {
		countGRPCNavHit.Inc()
	}
	return locs, nil
}

func grpcServerImplementationsUncounted(ctx context.Context, snapshot *cache.Snapshot, fset *token.FileSet, fn *types.Func) ([]protocol.Location, error) {
	// Find the package that declares fn, which is the package of generated
	// code, and its service table.
	pkg, err := packageDeclaring(ctx, snapshot, fset, fn)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		event.Error(ctx, "grpcnav: type-checking the declaring package", err)
		return nil, nil
	}
	binding, ok := grpcTableFor(pkg).binding(fn)
	if !ok {
		countGRPCNavMissNotGRPC.Inc()
		return nil, nil
	}

	// Search the workspace for implementations of the server-side method.
	var (
		mu    sync.Mutex
		cands []grpcCandidate
	)
	err = implementationsForObject(ctx, snapshot, pkg.FileSet(), binding.serverMethod, methodsets.Subtype,
		func(pkgpath metadata.PackagePath, name string, abstract bool, loc protocol.Location) {
			mu.Lock()
			cands = append(cands, grpcCandidate{pkgpath, name, abstract, loc})
			mu.Unlock()
		})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		event.Error(ctx, fmt.Sprintf("grpcnav: searching implementations of %s.%s",
			binding.service.fullName, binding.methodName), err)
		return nil, nil
	}

	// The files of the generating package, so that a method promoted into a
	// workspace type from the embedded UnimplementedXxxServer, whose location
	// is in the generated file, is discarded along with the generated code.
	genURIs := make(map[protocol.DocumentURI]bool)
	for _, pgf := range pkg.CompiledGoFiles() {
		genURIs[pgf.URI] = true
	}

	opts := snapshot.Options()
	locs := filterAndRankCandidates(cands, pkg.Metadata().PkgPath, genURIs,
		opts.GrpcServices, opts.GrpcImplementationDirs, snapshot.Folder())
	if len(locs) == 0 {
		countGRPCNavMissNoImpl.Inc()
		return nil, nil
	}
	kind := "unary"
	if binding.streaming {
		kind = "streaming"
	}
	event.Log(ctx, fmt.Sprintf("grpcnav: %s %s.%s (from %s.%s): reporting %d of %d implementations",
		kind, binding.service.fullName, binding.methodName,
		pkg.Metadata().Name, binding.service.desc.Name(), len(locs), len(cands)))
	return locs, nil
}

// packageDeclaring returns the type-checked package that declares fn, in the
// same realm of types as fn itself.
func packageDeclaring(ctx context.Context, snapshot *cache.Snapshot, fset *token.FileSet, fn *types.Func) (*cache.Package, error) {
	declPosn := safetoken.StartPosition(fset, fn.Pos())
	declURI := protocol.URIFromPath(declPosn.Filename)
	mps, err := snapshot.MetadataForFile(ctx, declURI, true)
	if err != nil {
		return nil, err
	}
	ids := make([]PackageID, len(mps))
	for i, mp := range mps {
		ids[i] = mp.ID
	}
	pkgs, err := snapshot.TypeCheck(ctx, ids...)
	if err != nil {
		return nil, err
	}
	// Prefer the variant whose types are the very ones fn belongs to, so that
	// object identity holds in [grpcTable.binding].
	for _, pkg := range pkgs {
		if pkg.Types() == fn.Pkg() {
			return pkg, nil
		}
	}
	if len(pkgs) > 0 {
		return pkgs[0], nil
	}
	return nil, fmt.Errorf("no packages for file %s", declURI)
}

// -- ALG-1: building the service table --

// buildGRPCServiceTable returns the gRPC service table of pkg, which is empty
// if pkg is not a package of code generated by protoc-gen-go-grpc.
//
// It is a pure function of pkg, and is therefore memoizable; see
// [grpcTableFor].
func buildGRPCServiceTable(pkg *cache.Package) *grpcTable {
	files := make([]*ast.File, 0, len(pkg.CompiledGoFiles()))
	for _, pgf := range pkg.CompiledGoFiles() {
		files = append(files, pgf.File)
	}
	return grpcServiceTable(pkg.Types(), pkg.TypesInfo(), files)
}

// grpcServiceTable implements [buildGRPCServiceTable] in terms of go/types
// alone, so that it may be tested without a cache.
func grpcServiceTable(tpkg *types.Package, info *types.Info, files []*ast.File) *grpcTable {
	table := &grpcTable{byClientMethod: make(map[*types.Func]grpcBinding)}

	// Collect the package-level variables of type grpc.ServiceDesc. The test
	// is on the type, not on the name of the variable, so that a change in the
	// naming convention of the generator does not break it.
	scope := tpkg.Scope()
	var descs []*types.Var
	for _, name := range scope.Names() {
		if v, ok := scope.Lookup(name).(*types.Var); ok && isServiceDescType(v.Type()) {
			descs = append(descs, v)
		}
	}
	if len(descs) == 0 {
		return table // not generated gRPC code
	}

	for _, desc := range descs {
		lit := valueSpecCompositeLit(files, desc)
		if lit == nil {
			continue // not initialized by a composite literal
		}
		svc := &grpcService{
			desc:        desc,
			methods:     make(map[string]bool),
			serverMeths: make(map[string]*types.Func),
		}
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok {
				continue
			}
			switch key.Name {
			case "ServiceName":
				svc.fullName = stringConst(info, kv.Value)
			case "HandlerType":
				svc.serverIface = pointerToInterface(info, kv.Value)
			case "Methods":
				for _, name := range descNames(info, kv.Value, "MethodName") {
					svc.methods[name] = false
				}
			case "Streams":
				for _, name := range descNames(info, kv.Value, "StreamName") {
					svc.methods[name] = true
				}
			}
		}
		if svc.fullName == "" || svc.serverIface == nil || len(svc.methods) == 0 {
			continue // not the shape we know how to interpret
		}

		// Record the methods of the server interface named by the descriptor.
		// The bookkeeping methods of the generated interface, such as
		// mustEmbedUnimplementedGreeterServer, are not named by the descriptor
		// and are thereby excluded.
		serverUnder, ok := svc.serverIface.Underlying().(*types.Interface)
		if !ok {
			continue
		}
		for m := range serverUnder.ExplicitMethods() {
			if _, ok := svc.methods[m.Name()]; ok && m.Signature().Recv() != nil {
				svc.serverMeths[m.Name()] = m
			}
		}
		if len(svc.serverMeths) == 0 {
			continue
		}

		svc.clientIface = findClientInterface(scope, svc)
		table.services = append(table.services, svc)

		if svc.clientIface != nil {
			if iface, ok := svc.clientIface.Underlying().(*types.Interface); ok {
				for m := range iface.ExplicitMethods() {
					server, ok := svc.serverMeths[m.Name()]
					if !ok {
						continue
					}
					table.byClientMethod[m] = grpcBinding{
						service:      svc,
						serverMethod: server,
						methodName:   m.Name(),
						streaming:    svc.methods[m.Name()],
					}
				}
			}
		}
	}
	return table
}

// isServiceDescType reports whether t is grpc.ServiceDesc, or a pointer to it.
func isServiceDescType(t types.Type) bool {
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj.Name() == "ServiceDesc" &&
		obj.Pkg() != nil &&
		obj.Pkg().Path() == grpcPkgPath
}

// valueSpecCompositeLit returns the composite literal that initializes the
// package-level variable v, or nil if v is initialized otherwise.
func valueSpecCompositeLit(files []*ast.File, v *types.Var) *ast.CompositeLit {
	for _, file := range files {
		if v.Pos() < file.FileStart || file.FileEnd < v.Pos() {
			continue
		}
		for _, decl := range file.Decls {
			decl, ok := decl.(*ast.GenDecl)
			if !ok || decl.Tok != token.VAR {
				continue
			}
			for _, spec := range decl.Specs {
				spec, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range spec.Names {
					if name.Pos() != v.Pos() || i >= len(spec.Values) {
						continue
					}
					lit, _ := ast.Unparen(spec.Values[i]).(*ast.CompositeLit)
					return lit
				}
			}
		}
		return nil // the declaring file has no such variable ("can't happen")
	}
	return nil
}

// stringConst returns the value of e if it is a constant string, or "".
func stringConst(info *types.Info, e ast.Expr) string {
	if tv, ok := info.Types[e]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
		return constant.StringVal(tv.Value)
	}
	return ""
}

// pointerToInterface returns the named interface type T of an expression whose
// type is *T, as in the HandlerType field's `(*GreeterServer)(nil)`. It
// returns nil if the expression does not have such a type.
func pointerToInterface(info *types.Info, e ast.Expr) *types.Named {
	ptr, ok := types.Unalias(info.TypeOf(e)).(*types.Pointer)
	if !ok {
		return nil
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	if !ok {
		return nil
	}
	if _, ok := named.Underlying().(*types.Interface); !ok {
		return nil
	}
	return named
}

// descNames returns the values of the field named by key ("MethodName" or
// "StreamName") of each element of the slice literal e, which is the value of
// the Methods or Streams field of a ServiceDesc.
func descNames(info *types.Info, e ast.Expr, key string) []string {
	lit, ok := ast.Unparen(e).(*ast.CompositeLit)
	if !ok {
		return nil
	}
	var names []string
	for _, elt := range lit.Elts {
		elt, ok := ast.Unparen(elt).(*ast.CompositeLit)
		if !ok {
			continue
		}
		for _, field := range elt.Elts {
			kv, ok := field.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == key {
				if name := stringConst(info, kv.Value); name != "" {
					names = append(names, name)
				}
			}
		}
	}
	return names
}

// findClientInterface returns the interface of the package scope that is the
// client counterpart of svc.serverIface: the one, other than serverIface
// itself, whose method names include every RPC method of the service.
//
// The service descriptor does not name the client interface, so it is
// recovered by this comparison of method sets. If two interfaces are equally
// good candidates the result is nil, since a wrong answer would change the
// behavior of definition on an unrelated interface.
func findClientInterface(scope *types.Scope, svc *grpcService) *types.Named {
	var best *types.Named
	bestExtra := -1 // number of methods of best that are not RPC methods
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}
		named, ok := types.Unalias(tn.Type()).(*types.Named)
		if !ok || named == svc.serverIface {
			continue
		}
		iface, ok := named.Underlying().(*types.Interface)
		if !ok {
			continue
		}
		extra := 0
		found := 0
		for m := range iface.ExplicitMethods() {
			if _, ok := svc.methods[m.Name()]; ok {
				found++
			} else {
				extra++
			}
		}
		if found < len(svc.methods) {
			continue // does not cover the service
		}
		switch {
		case bestExtra < 0 || extra < bestExtra:
			best, bestExtra = named, extra
		case extra == bestExtra:
			best = nil // ambiguous; keep bestExtra so that a worse match cannot win
		}
	}
	return best
}

// -- ALG-3: filtering and ranking the candidates --

// A grpcCandidate is one result of the global search for implementations.
type grpcCandidate struct {
	pkgpath  metadata.PackagePath
	name     string
	abstract bool // the result is an interface or an interface method
	loc      protocol.Location
}

// filterAndRankCandidates returns the locations of cands that plausibly
// implement a gRPC service method, best first.
//
// Interfaces and the declarations of the generating package itself (notably
// UnimplementedXxxServer, whether found there or promoted into a workspace
// type by embedding) are discarded. Of the rest, those beneath a directory
// matching dirs are reported first; if none matches, dirs is ignored rather
// than reporting nothing at all.
func filterAndRankCandidates(cands []grpcCandidate, genPkgPath metadata.PackagePath, genURIs map[protocol.DocumentURI]bool, services, dirs []string, folder protocol.DocumentURI) []protocol.Location {
	type ranked struct {
		rank int // 0: beneath a matching directory; 1: elsewhere
		loc  protocol.Location
	}
	patterns := expandServicePatterns(dirs, services)
	var (
		result    []ranked
		matched   bool
		unmatched bool
	)
	for _, cand := range cands {
		if cand.abstract || cand.pkgpath == genPkgPath || genURIs[cand.loc.URI] {
			continue
		}
		rank := 0
		if len(patterns) > 0 {
			rank = 1
			if rel, ok := relativeToFolder(cand.loc.URI, folder); ok {
				for _, pattern := range patterns {
					if matchGlob(pattern, rel) {
						rank = 0
						break
					}
				}
			}
		}
		if rank == 0 {
			matched = true
		} else {
			unmatched = true
		}
		result = append(result, ranked{rank, cand.loc})
	}

	// Safety valve: a configuration that has drifted from the layout of the
	// workspace must not suppress every result.
	if !matched && unmatched {
		countGRPCNavSafetyValve.Inc()
		for i := range result {
			result[i].rank = 0
		}
	}

	slices.SortStableFunc(result, func(x, y ranked) int {
		if x.rank != y.rank {
			return x.rank - y.rank
		}
		return protocol.CompareLocation(x.loc, y.loc)
	})
	locs := make([]protocol.Location, 0, len(result))
	for _, r := range result {
		if len(locs) > 0 && locs[len(locs)-1] == r.loc {
			continue // de-duplicate (equal locations are adjacent)
		}
		locs = append(locs, r.loc)
	}
	if len(locs) == 0 {
		return nil
	}
	return locs
}

// expandServicePatterns returns dirs with each ${service} placeholder replaced
// by each of services, or by "*" if services is empty.
func expandServicePatterns(dirs, services []string) []string {
	const placeholder = "${service}"
	var patterns []string
	for _, dir := range dirs {
		if !strings.Contains(dir, placeholder) {
			patterns = append(patterns, dir)
			continue
		}
		if len(services) == 0 {
			patterns = append(patterns, strings.ReplaceAll(dir, placeholder, "*"))
			continue
		}
		for _, service := range services {
			patterns = append(patterns, strings.ReplaceAll(dir, placeholder, service))
		}
	}
	return patterns
}

// relativeToFolder returns the slash-separated path of uri relative to folder.
func relativeToFolder(uri, folder protocol.DocumentURI) (string, bool) {
	if folder == "" || !folder.Encloses(uri) {
		return "", false
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(uri.Path(), folder.Path()), "/")
	if rel == "" {
		return "", false
	}
	return rel, true
}

// matchGlob reports whether the slash-separated path matches pattern, in which
// a "**" segment matches zero or more segments, and any other segment is
// matched by [path.Match].
func matchGlob(pattern, target string) bool {
	return matchSegments(strings.Split(pattern, "/"), strings.Split(target, "/"))
}

func matchSegments(pattern, target []string) bool {
	for len(pattern) > 0 {
		if pattern[0] == "**" {
			// Match zero or more segments.
			for i := 0; i <= len(target); i++ {
				if matchSegments(pattern[1:], target[i:]) {
					return true
				}
			}
			return false
		}
		if len(target) == 0 {
			return false
		}
		if ok, err := path.Match(pattern[0], target[0]); err != nil || !ok {
			return false
		}
		pattern, target = pattern[1:], target[1:]
	}
	return len(target) == 0
}
