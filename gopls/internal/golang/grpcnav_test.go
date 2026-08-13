// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package golang

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"testing"

	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/protocol"
)

// grpcStubSrc declares the part of google.golang.org/grpc that the generated
// code in the tests below refers to.
const grpcStubSrc = `package grpc

import "context"

type CallOption interface{ privateCallOption() }

type ClientConnInterface interface {
	Invoke(ctx context.Context, method string, args, reply any, opts ...CallOption) error
}

type MethodDesc struct {
	MethodName string
	Handler    any
}

type StreamDesc struct {
	StreamName    string
	Handler       any
	ServerStreams bool
}

type ServiceDesc struct {
	ServiceName string
	HandlerType any
	Methods     []MethodDesc
	Streams     []StreamDesc
	Metadata    any
}
`

// checkGRPCTable type-checks src as a package importing the grpc stub, and
// returns its gRPC service table.
func checkGRPCTable(t *testing.T, src string) (*grpcTable, *types.Package) {
	t.Helper()

	fset := token.NewFileSet()
	grpcFile, err := parser.ParseFile(fset, "grpc.go", grpcStubSrc, 0)
	if err != nil {
		t.Fatal(err)
	}
	conf := types.Config{Importer: importer.Default()}
	grpcPkg, err := conf.Check(grpcPkgPath, fset, []*ast.File{grpcFile}, nil)
	if err != nil {
		t.Fatalf("type-checking the grpc stub: %v", err)
	}

	file, err := parser.ParseFile(fset, "helloworld_grpc.pb.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Types: make(map[ast.Expr]types.TypeAndValue),
		Defs:  make(map[*ast.Ident]types.Object),
		Uses:  make(map[*ast.Ident]types.Object),
	}
	conf2 := types.Config{
		Importer: importerFunc(func(path string) (*types.Package, error) {
			if path == grpcPkgPath {
				return grpcPkg, nil
			}
			return importer.Default().Import(path)
		}),
	}
	pkg, err := conf2.Check("example.com/helloworld", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("type-checking the generated code: %v", err)
	}
	return grpcServiceTable(pkg, info, []*ast.File{file}), pkg
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

// generatedSrc is the shape of the code that protoc-gen-go-grpc generates,
// reduced to what the service table depends on.
const generatedSrc = `package helloworld

import (
	context "context"
	grpc "google.golang.org/grpc"
)

type HelloRequest struct{}
type HelloReply struct{}

type GreeterClient interface {
	SayHello(ctx context.Context, in *HelloRequest, opts ...grpc.CallOption) (*HelloReply, error)
	ListGreetings(ctx context.Context, in *HelloRequest, opts ...grpc.CallOption) (*HelloReply, error)
}

type GreeterServer interface {
	SayHello(context.Context, *HelloRequest) (*HelloReply, error)
	ListGreetings(*HelloRequest, any) error
	mustEmbedUnimplementedGreeterServer()
}

type UnsafeGreeterServer interface {
	mustEmbedUnimplementedGreeterServer()
}

var Greeter_ServiceDesc = grpc.ServiceDesc{
	ServiceName: "helloworld.Greeter",
	HandlerType: (*GreeterServer)(nil),
	Methods: []grpc.MethodDesc{
		{MethodName: "SayHello"},
	},
	Streams: []grpc.StreamDesc{
		{StreamName: "ListGreetings", ServerStreams: true},
	},
	Metadata: "helloworld.proto",
}
`

func TestGRPCServiceTable(t *testing.T) {
	table, pkg := checkGRPCTable(t, generatedSrc)

	if len(table.services) != 1 {
		t.Fatalf("got %d services, want 1", len(table.services))
	}
	svc := table.services[0]
	if svc.fullName != "helloworld.Greeter" {
		t.Errorf("service name = %q, want helloworld.Greeter", svc.fullName)
	}
	if svc.serverIface == nil || svc.serverIface.Obj().Name() != "GreeterServer" {
		t.Errorf("server interface = %v, want GreeterServer", svc.serverIface)
	}
	if svc.clientIface == nil || svc.clientIface.Obj().Name() != "GreeterClient" {
		t.Fatalf("client interface = %v, want GreeterClient", svc.clientIface)
	}

	// mustEmbedUnimplementedGreeterServer is not named by the descriptor, and
	// so is not a service method.
	if _, ok := svc.methods["mustEmbedUnimplementedGreeterServer"]; ok {
		t.Error("mustEmbedUnimplementedGreeterServer was mistaken for an RPC method")
	}
	if got, want := svc.methods["SayHello"], false; got != want {
		t.Errorf("SayHello streaming = %v, want %v", got, want)
	}
	if got, want := svc.methods["ListGreetings"], true; got != want {
		t.Errorf("ListGreetings streaming = %v, want %v", got, want)
	}

	// Each method of the client interface maps to the server method of the
	// same name.
	client := pkg.Scope().Lookup("GreeterClient").Type().Underlying().(*types.Interface)
	for m := range client.ExplicitMethods() {
		binding, ok := table.binding(m)
		if !ok {
			t.Errorf("no binding for GreeterClient.%s", m.Name())
			continue
		}
		if binding.serverMethod.Name() != m.Name() {
			t.Errorf("GreeterClient.%s is bound to %s", m.Name(), binding.serverMethod.Name())
		}
		if got := binding.serverMethod.Signature().Recv(); got == nil ||
			types.Unalias(got.Type()) != svc.serverIface {
			t.Errorf("the server method of %s is not a method of GreeterServer", m.Name())
		}
	}
}

func TestGRPCServiceTableRejects(t *testing.T) {
	// Each of these is a ServiceDesc that we must not interpret. None may
	// panic, and none may yield a service.
	for _, test := range []struct {
		name string
		desc string
	}{
		{"nil HandlerType", `
var Greeter_ServiceDesc = grpc.ServiceDesc{
	ServiceName: "helloworld.Greeter",
	HandlerType: nil,
	Methods:     []grpc.MethodDesc{{MethodName: "SayHello"}},
}`},
		{"HandlerType is a variable", `
var handlerType any = (*GreeterServer)(nil)

var Greeter_ServiceDesc = grpc.ServiceDesc{
	ServiceName: "helloworld.Greeter",
	HandlerType: handlerType,
	Methods:     []grpc.MethodDesc{{MethodName: "SayHello"}},
}`},
		{"HandlerType is not an interface", `
var Greeter_ServiceDesc = grpc.ServiceDesc{
	ServiceName: "helloworld.Greeter",
	HandlerType: (*HelloRequest)(nil),
	Methods:     []grpc.MethodDesc{{MethodName: "SayHello"}},
}`},
		{"no ServiceName", `
var Greeter_ServiceDesc = grpc.ServiceDesc{
	HandlerType: (*GreeterServer)(nil),
	Methods:     []grpc.MethodDesc{{MethodName: "SayHello"}},
}`},
		{"ServiceName is not constant", `
var name = serviceName()

func serviceName() string { return "helloworld.Greeter" }

var Greeter_ServiceDesc = grpc.ServiceDesc{
	ServiceName: name,
	HandlerType: (*GreeterServer)(nil),
	Methods:     []grpc.MethodDesc{{MethodName: "SayHello"}},
}`},
		{"no methods", `
var Greeter_ServiceDesc = grpc.ServiceDesc{
	ServiceName: "helloworld.Greeter",
	HandlerType: (*GreeterServer)(nil),
}`},
		{"not a composite literal", `
var Greeter_ServiceDesc = newDesc()

func newDesc() grpc.ServiceDesc {
	return grpc.ServiceDesc{
		ServiceName: "helloworld.Greeter",
		HandlerType: (*GreeterServer)(nil),
		Methods:     []grpc.MethodDesc{{MethodName: "SayHello"}},
	}
}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			src := `package helloworld

import (
	context "context"
	grpc "google.golang.org/grpc"
)

type HelloRequest struct{}
type HelloReply struct{}

type GreeterClient interface {
	SayHello(ctx context.Context, in *HelloRequest, opts ...grpc.CallOption) (*HelloReply, error)
}

type GreeterServer interface {
	SayHello(context.Context, *HelloRequest) (*HelloReply, error)
	mustEmbedUnimplementedGreeterServer()
}
` + test.desc

			table, _ := checkGRPCTable(t, src)
			if len(table.services) != 0 || len(table.byClientMethod) != 0 {
				t.Errorf("got %d services and %d bindings, want none",
					len(table.services), len(table.byClientMethod))
			}
		})
	}
}

// TestGRPCServiceTableNotGRPC checks that a package with no grpc.ServiceDesc
// yields an empty table, however much its declarations look like gRPC.
func TestGRPCServiceTableNotGRPC(t *testing.T) {
	table, _ := checkGRPCTable(t, `package helloworld

import context "context"

type StorageClient interface {
	Put(ctx context.Context, key string) error
}

type StorageServer interface {
	Put(ctx context.Context, key string) error
}
`)
	if len(table.services) != 0 || len(table.byClientMethod) != 0 {
		t.Errorf("got %d services and %d bindings, want none",
			len(table.services), len(table.byClientMethod))
	}
}

// TestGRPCClientInterfaceAmbiguous checks that when the client interface
// cannot be identified unambiguously, no binding is recorded: reporting the
// implementations of the wrong service is worse than reporting none.
func TestGRPCClientInterfaceAmbiguous(t *testing.T) {
	table, _ := checkGRPCTable(t, `package helloworld

import (
	context "context"
	grpc "google.golang.org/grpc"
)

type HelloRequest struct{}
type HelloReply struct{}

type GreeterClient interface {
	SayHello(ctx context.Context, in *HelloRequest, opts ...grpc.CallOption) (*HelloReply, error)
}

// A second interface with exactly the same method names.
type GreeterClientV2 interface {
	SayHello(ctx context.Context, in *HelloRequest, opts ...grpc.CallOption) (*HelloReply, error)
}

type GreeterServer interface {
	SayHello(context.Context, *HelloRequest) (*HelloReply, error)
	mustEmbedUnimplementedGreeterServer()
}

var Greeter_ServiceDesc = grpc.ServiceDesc{
	ServiceName: "helloworld.Greeter",
	HandlerType: (*GreeterServer)(nil),
	Methods:     []grpc.MethodDesc{{MethodName: "SayHello"}},
}
`)
	if len(table.services) != 1 {
		t.Fatalf("got %d services, want 1", len(table.services))
	}
	if got := table.services[0].clientIface; got != nil {
		t.Errorf("client interface = %v, want none (ambiguous)", got)
	}
	if len(table.byClientMethod) != 0 {
		t.Errorf("got %d bindings, want none", len(table.byClientMethod))
	}
}

const (
	genPkgPath = metadata.PackagePath("mod.com/proto/helloworld")
	folder     = protocol.DocumentURI("file:///workspace")
)

// loc returns a location for a workspace-relative path.
func loc(rel string, line uint32) protocol.Location {
	return protocol.Location{
		URI: folder + protocol.DocumentURI("/"+rel),
		Range: protocol.Range{
			Start: protocol.Position{Line: line},
			End:   protocol.Position{Line: line, Character: 8},
		},
	}
}

func TestFilterAndRankCandidates(t *testing.T) {
	var (
		handler   = loc("services/greeter/internal/handler/handler.go", 10)
		handler2  = loc("services/greeter/internal/handler/handler.go", 20)
		adapter   = loc("services/greeter/adapter/grpc/server.go", 5)
		mock      = loc("mocks/greeter.go", 3)
		generated = loc("proto/helloworld/helloworld_grpc.pb.go", 100)
		external  = protocol.Location{URI: "file:///elsewhere/impl.go"}
	)
	genURIs := map[protocol.DocumentURI]bool{generated.URI: true}

	all := []grpcCandidate{
		{"mod.com/mocks", "MockGreeterServer", false, mock},
		{genPkgPath, "UnimplementedGreeterServer", false, generated},
		{"mod.com/services/greeter/internal/handler", "Server", false, handler},
		{genPkgPath, "GreeterServer", true, loc("proto/helloworld/helloworld_grpc.pb.go", 50)},
	}

	for _, test := range []struct {
		name           string
		cands          []grpcCandidate
		services, dirs []string
		want           []protocol.Location
	}{
		{
			name:  "no configuration: implementations only, sorted",
			cands: all,
			want:  []protocol.Location{mock, handler},
		},
		{
			name:     "matching directories come first",
			cands:    all,
			services: []string{"greeter"},
			dirs:     []string{"services/${service}/internal/handler/**"},
			want:     []protocol.Location{handler, mock},
		},
		{
			name:     "several patterns and services",
			cands:    append(slices.Clone(all), grpcCandidate{"mod.com/services/greeter/adapter/grpc", "Adapter", false, adapter}),
			services: []string{"greeter", "billing"},
			dirs: []string{
				"services/${service}/adapter/grpc/**",
				"services/${service}/internal/handler/**",
			},
			want: []protocol.Location{adapter, handler, mock},
		},
		{
			name:     "safety valve: a stale configuration matches nothing",
			cands:    all,
			services: []string{"greeter"},
			dirs:     []string{"cmd/${service}/nonexistent/**"},
			want:     []protocol.Location{mock, handler},
		},
		{
			name:  "no services: ${service} matches any one directory",
			cands: all,
			dirs:  []string{"services/${service}/internal/handler/**"},
			want:  []protocol.Location{handler, mock},
		},
		{
			// A candidate that cannot be made relative to the workspace folder
			// matches no pattern, and so is ranked after those that do.
			name:  "candidates outside the workspace are ranked last",
			cands: append(slices.Clone(all), grpcCandidate{"other.com/impl", "Server", false, external}),
			dirs:  []string{"services/**"},
			want:  []protocol.Location{handler, external, mock},
		},
		{
			name:  "duplicate locations are removed",
			cands: []grpcCandidate{{"mod.com/x", "A", false, handler}, {"mod.com/y", "B", false, handler}},
			want:  []protocol.Location{handler},
		},
		{
			name:  "only generated code: no candidates",
			cands: all[1:2],
			want:  nil,
		},
		{
			name:  "several locations in one file are ordered by position",
			cands: []grpcCandidate{{"mod.com/h", "B", false, handler2}, {"mod.com/h", "A", false, handler}},
			want:  []protocol.Location{handler, handler2},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := filterAndRankCandidates(test.cands, genPkgPath, genURIs, test.services, test.dirs, folder)
			if !slices.Equal(got, test.want) {
				t.Errorf("filterAndRankCandidates:\ngot  %v\nwant %v", got, test.want)
			}
			// The order must not depend on the order of the candidates, which
			// the concurrent search does not determine.
			reversed := slices.Clone(test.cands)
			slices.Reverse(reversed)
			if got2 := filterAndRankCandidates(reversed, genPkgPath, genURIs, test.services, test.dirs, folder); !slices.Equal(got, got2) {
				t.Errorf("filterAndRankCandidates is not deterministic:\n%v\n%v", got, got2)
			}
		})
	}
}

func TestExpandServicePatterns(t *testing.T) {
	for _, test := range []struct {
		dirs, services, want []string
	}{
		{nil, nil, nil},
		{[]string{"services/**"}, nil, []string{"services/**"}},
		{[]string{"services/**"}, []string{"a"}, []string{"services/**"}},
		{[]string{"services/${service}/**"}, nil, []string{"services/*/**"}},
		{
			[]string{"services/${service}/**", "cmd/${service}"},
			[]string{"a", "b"},
			[]string{"services/a/**", "services/b/**", "cmd/a", "cmd/b"},
		},
	} {
		got := expandServicePatterns(test.dirs, test.services)
		if !slices.Equal(got, test.want) {
			t.Errorf("expandServicePatterns(%v, %v) = %v, want %v",
				test.dirs, test.services, got, test.want)
		}
	}
}

func TestMatchGlob(t *testing.T) {
	for _, test := range []struct {
		pattern, target string
		want            bool
	}{
		{"services/**", "services/greeter/handler.go", true},
		{"services/**", "services", true}, // "**" matches zero segments
		{"**", "a/b/c.go", true},
		{"a/**/handler/**", "a/handler/x.go", true},       // ** matches zero directories
		{"a/**/handler/**", "a/b/c/handler/x.go", true},   // ... or several
		{"a/**/handler/**", "a/b/c/handlers/x.go", false}, // not a prefix match
		{"services/*/handler/*", "services/a/handler/x.go", true},
		{"services/*/handler/*", "services/a/b/handler/x.go", false}, // * is one segment
		{"services/a/**", "services/b/x.go", false},
		{"services/a", "services/a", true},
		{"services/a", "services/a/x.go", false},
	} {
		if got := matchGlob(test.pattern, test.target); got != test.want {
			t.Errorf("matchGlob(%q, %q) = %v, want %v", test.pattern, test.target, got, test.want)
		}
	}
}

func TestRelativeToFolder(t *testing.T) {
	for _, test := range []struct {
		uri  protocol.DocumentURI
		want string
	}{
		{folder + "/a/b.go", "a/b.go"},
		{folder + "/b.go", "b.go"},
		{folder, ""},
		{"file:///other/b.go", ""},
	} {
		got, ok := relativeToFolder(test.uri, folder)
		if ok != (test.want != "") || got != test.want {
			t.Errorf("relativeToFolder(%q) = (%q, %v), want %q", test.uri, got, ok, test.want)
		}
	}
}
