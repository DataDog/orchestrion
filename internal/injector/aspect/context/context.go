// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package context

import (
	gocontext "context"
	"go/ast"
	"go/types"
	"sync"

	"github.com/DataDog/orchestrion/internal/injector/typed"
	"github.com/dave/dst"
	"github.com/dave/dst/dstutil"
	"github.com/rs/zerolog"
)

type AspectContext interface {
	// Chain returns the node chain at this context.
	Chain() *NodeChain

	// Node returns the node represented by this context. Upon entering a join
	// point, this is the node being inspected. Upon entering advice, this is the
	// node being advised.
	Node() dst.Node

	// Parent returns an AspectContext representing the current node's parent.
	// Returns nil if the current node is the root of the AST (usually true of
	// the *dst.File node).
	Parent() AspectContext

	// Config loops up the node chain to find a value for the provided
	// configuration key.
	Config(string) (string, bool)

	// File provides direct access to the AST file containing the current node.
	File() *dst.File

	// ImportPath returns the import path for the package containing this node.
	ImportPath() string

	// Package returns the name of the package containing this node.
	Package() string

	// TestMain returns true if the current node is in a synthetic main package.
	TestMain() bool

	// Release returns this context to the memory pool so that it can be reused
	// later.
	Release()

	// ResolveType resolves a dst.Expr to its corresponding types.Type.
	ResolveType(dst.Expr) types.Type

	// ObjectOf returns the object referenced by an identifier or selector.
	// It returns nil if the object is unavailable.
	ObjectOf(dst.Expr) types.Object

	// Importer returns the type importer that was used to type-check the files
	// this node belongs to. It resolves packages exactly as the compiler sees
	// them (backed by the compilation's importcfg), so it should be preferred
	// over creating new importers. It may return nil if no importer is available.
	Importer() types.Importer
}

type AdviceContext interface {
	AspectContext

	// Child creates a child of this context using the supplied node, property
	// name and index.
	Child(dst.Node, string, int) AdviceContext

	// ReplaceNode replaces the current AST node with the supplied one.
	ReplaceNode(dst.Node)

	// ParseSource parses Go source code from the provided bytes and returns a
	// *dst.File value.
	ParseSource([]byte) (*dst.File, error)

	// AddImport records a new synthetic import on this context.
	AddImport(path string, alias string) bool

	// AddLink records a new link-time requirement on this context.
	AddLink(string) bool

	// EnsureMinGoLang ensures that the current compile unit uses at least the
	// specified language level when passed to the compiler.
	EnsureMinGoLang(GoLangVersion)
}

type (
	context struct {
		log *zerolog.Logger

		*NodeChain
		cursor *dstutil.Cursor

		// Common to all contexts in the same hierarchy...
		file         *dst.File
		refMap       *typed.ReferenceMap
		minGoLang    *GoLangVersion
		sourceParser SourceParser
		importPath   string
		testMain     bool
		typeInfo     types.Info
		nodeMap      map[dst.Node]ast.Node
		importer     types.Importer
	}

	SourceParser interface {
		Parse(any) (*dst.File, error)
	}
)

var contextPool = sync.Pool{New: func() any { return new(context) }}

type ContextArgs struct {
	// Cursor denotes the current node and its context in the AST.
	Cursor *dstutil.Cursor
	// ImportPath is the fully qualified import path of the package containing the
	// current AST.
	ImportPath string
	// File is the AST of the file which the current node belongs in.
	File *dst.File
	// RefMap is the output reference map that will collect all synthetic
	// references added to the AST.
	RefMap *typed.ReferenceMap
	// SourceParser is used to parse generated source files.
	SourceParser SourceParser
	// MinGoLang is a pointer to the result value containing the minimum Go
	// language level required by the compile unit after it has been modified.
	MinGoLang *GoLangVersion
	// TestMain is true when injecting into a synthetic main package.
	TestMain bool
	// TypeInfo contains type information about the AST.
	TypeInfo types.Info
	// NodeMap maps dst.Node to ast.Node.
	NodeMap map[dst.Node]ast.Node
	// Importer is used to resolve the types of packages referenced by qualified
	// name (e.g. when resolving interfaces used by join points and advice).
	// If nil, no importer is available to advice and join points.
	Importer types.Importer
}

// Context returns a new [*context] instance that represents the node at the
// provided cursor. The [context.Release] function should be called on values
// returned by this function to allow for memory re-use, which can significantly
// reduce allocations performed during AST traversal.
func (n *NodeChain) Context(ctx gocontext.Context, args ContextArgs) *context {
	c, _ := contextPool.Get().(*context)
	*c = context{
		log: zerolog.Ctx(ctx),

		NodeChain: n,
		cursor:    args.Cursor,

		file:         args.File,
		refMap:       args.RefMap,
		minGoLang:    args.MinGoLang,
		sourceParser: args.SourceParser,
		importPath:   args.ImportPath,
		testMain:     args.TestMain,
		typeInfo:     args.TypeInfo,
		nodeMap:      args.NodeMap,
		importer:     args.Importer,
	}

	return c
}

// Release returns the [*context] to the pool so that it can be reused later.
// Proper use can significantly reduce memory allocations performed during AST
// traversal.
func (c *context) Release() {
	*c = context{} // Zero it off
	contextPool.Put(c)
}

// Child returns a child context of this context, representing the provided node
// that is found at the specified property name or index. The [context.Release]
// function should be called on values returned by this function to allow for
// memory re-use, which can significantly reduce allocations performed during
// AST traversal.
func (c *context) Child(node dst.Node, property string, index int) AdviceContext {
	r, _ := contextPool.Get().(*context)
	*r = context{
		log: c.log,

		NodeChain: &NodeChain{
			parent: c.NodeChain,
			node:   node,
			name:   property,
			index:  index,
		},
		cursor:       nil,
		file:         c.file,
		refMap:       c.refMap,
		minGoLang:    c.minGoLang,
		sourceParser: c.sourceParser,
		importPath:   c.importPath,
		testMain:     c.testMain,
		typeInfo:     c.typeInfo,
		nodeMap:      c.nodeMap,
		importer:     c.importer,
	}

	return r
}

// Chain returns the backing [*NodeChain] for this context. Using this to
// traverse the current node's ancestry is more efficient than using
// [context.Parent].
func (c *context) Chain() *NodeChain {
	return c.NodeChain
}

// Parent returns a new [*context] representing the parent of the current node.
// The [context.Release] function should be called on values returned by this
// function to allow for memory re-use, which can significantly reduce
// allocations performed during AST traversal.
func (c *context) Parent() AspectContext {
	parent := c.NodeChain.parent
	if parent == nil {
		return nil
	}

	p, _ := contextPool.Get().(*context)
	*p = context{
		NodeChain:  parent,
		file:       c.file,
		refMap:     c.refMap,
		importPath: c.importPath,
		typeInfo:   c.typeInfo,
		nodeMap:    c.nodeMap,
		importer:   c.importer,
	}

	return p
}

func (c *context) ReplaceNode(newNode dst.Node) {
	if c.cursor == nil {
		panic("illegal attempt to replace a node without a cursor!")
	}
	c.cursor.Replace(newNode)
	c.node = newNode
}

func (c *context) File() *dst.File {
	return c.file
}

func (c *context) ImportPath() string {
	return c.importPath
}

func (c *context) Package() string {
	return c.file.Name.Name
}

func (c *context) TestMain() bool {
	return c.testMain
}

// Importer returns the importer used to type-check the files this node belongs
// to, so that types can be resolved consistently with what the compiler sees.
// It may be nil when no type-checking importer is available.
func (c *context) Importer() types.Importer {
	return c.importer
}

func (c *context) ParseSource(bytes []byte) (*dst.File, error) {
	return c.sourceParser.Parse(bytes)
}

func (c *context) AddImport(path string, name string) bool {
	nodeChain := []dst.Node{c.node}
	for p := c.NodeChain.parent; p != nil; p = p.parent {
		nodeChain = append(nodeChain, p.node)
	}

	return c.refMap.AddImport(c.file, nodeChain, path, name)
}

func (c *context) AddLink(path string) bool {
	return c.refMap.AddLink(c.file, path)
}

func (c *context) EnsureMinGoLang(lang GoLangVersion) {
	c.minGoLang.SetAtLeast(lang)
}

// ResolveType resolves a dst.Expr to its corresponding types.Type within the
// current context.
func (c *context) ResolveType(expr dst.Expr) types.Type {
	// Convert dst.Expr to ast.Expr using the nodeMap.
	astNode, ok := c.nodeMap[expr]
	if !ok {
		return nil
	}

	// Convert ast.Node to ast.Expr.
	astExpr, ok := astNode.(ast.Expr)
	if !ok {
		c.log.Error().Msgf("node %v is not an ast.Expr", astNode)
		return nil
	}

	// Get the type from the typeInfo map.
	if t, ok := c.typeInfo.Types[astExpr]; ok {
		return t.Type
	}

	// For identifiers, try to get the type from Uses.
	if astIdent, ok := astExpr.(*ast.Ident); ok {
		if obj, ok := c.typeInfo.Uses[astIdent]; ok {
			return obj.Type()
		}
	}

	// For selector expressions (pkg.Type), try Uses on the selector.
	if selExpr, ok := astExpr.(*ast.SelectorExpr); ok {
		if obj, ok := c.typeInfo.Uses[selExpr.Sel]; ok {
			return obj.Type()
		}
	}

	// For star expressions (*Type), resolve the underlying type and return a pointer.
	if starExpr, ok := astExpr.(*ast.StarExpr); ok {
		// Find the dst.Expr corresponding to starExpr.X via reverse nodeMap lookup.
		var dstX dst.Expr
		for dNode, aNode := range c.nodeMap {
			if aNode == starExpr.X {
				if dExpr, ok := dNode.(dst.Expr); ok {
					dstX = dExpr
				}
				break
			}
		}

		if dstX != nil {
			if underlying := c.ResolveType(dstX); underlying != nil {
				return types.NewPointer(underlying)
			}
		} else {
			// Fallback: if nodeMap reverse lookup failed (e.g., locally-defined types
			// in function parameter position like *CustomContext), try typeInfo.Uses
			// directly on the identifier.
			if ident, ok := starExpr.X.(*ast.Ident); ok {
				if obj, ok := c.typeInfo.Uses[ident]; ok {
					return types.NewPointer(obj.Type())
				}
			}
		}
	}

	// For index expressions (generic type instantiations like Type[T])
	if indexExpr, ok := astExpr.(*ast.IndexExpr); ok {
		if t, ok := c.typeInfo.Types[indexExpr]; ok {
			return t.Type
		}
	}

	// For index list expressions (generic types with multiple parameters like Type[T, U])
	if indexListExpr, ok := astExpr.(*ast.IndexListExpr); ok {
		if t, ok := c.typeInfo.Types[indexListExpr]; ok {
			return t.Type
		}
	}

	return nil
}

func (c *context) ObjectOf(expr dst.Expr) types.Object {
	var ident *ast.Ident
	switch node := c.nodeMap[expr].(type) {
	case *ast.Ident:
		ident = node
	case *ast.SelectorExpr:
		ident = node.Sel
	default:
		return nil
	}
	return c.typeInfo.Uses[ident]
}

// IsGenericFunction reports whether expr refers to a declared generic function.
// Use the declaration because instantiated method signatures can omit receivers.
func IsGenericFunction(ctx AspectContext, expr dst.Expr) bool {
	fn, ok := ctx.ObjectOf(expr).(*types.Func)
	if !ok {
		return false
	}
	signature, ok := fn.Type().(*types.Signature)
	return ok && signature.Recv() == nil && signature.TypeParams().Len() > 0
}

// UnwrapParenExprs strips parenthesis wrappers from a call callee expression.
func UnwrapParenExprs(expr dst.Expr) dst.Expr {
	for {
		paren, ok := expr.(*dst.ParenExpr)
		if !ok {
			return expr
		}
		expr = paren.X
	}
}

// CallCalleeTarget returns a pointer to the innermost non-parenthesis callee
// of a call, unwrapping any number of parenthesis wrappers.
func CallCalleeTarget(fun *dst.Expr) *dst.Expr {
	for {
		paren, ok := (*fun).(*dst.ParenExpr)
		if !ok {
			return fun
		}
		fun = &paren.X
	}
}

// InstantiatedFunctionTarget returns the operand of an explicit instantiation
// only when type information identifies it as a declared generic function.
func InstantiatedFunctionTarget(ctx AspectContext, expr dst.Expr) (*dst.Expr, bool) {
	var target *dst.Expr
	switch indexed := expr.(type) {
	case *dst.IndexExpr:
		target = &indexed.X
	case *dst.IndexListExpr:
		target = &indexed.X
	default:
		return nil, false
	}
	if !IsGenericFunction(ctx, *target) {
		return nil, false
	}
	return target, true
}
