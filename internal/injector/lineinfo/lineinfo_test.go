// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package lineinfo

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"go/version"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/dave/dst"
	"github.com/dave/dst/decorator"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The source used by the lineinfo tests: a woven statement is inserted at the top of f's body,
// which shifts the original lines below it, exactly like advice does.
const testSource = `package p

func f() {
	probe()
}

func g() {
	probe()
}

func probe() { println("x") }
`

// wovenFile parses the test source, decorates it, and inserts a generated statement at the top of
// f's body. The statement maps to no original node, so everything below it drifts.
func wovenFile(t *testing.T) (*decorator.Decorator, *dst.File, *token.FileSet) {
	t.Helper()

	fset := token.NewFileSet()
	astFile, err := parser.ParseFile(fset, "input.go", testSource, parser.ParseComments)
	require.NoError(t, err, "the test source must parse")

	dec := decorator.NewDecorator(fset)
	file, err := dec.DecorateFile(astFile)
	require.NoError(t, err, "the test source must decorate")

	for _, decl := range file.Decls {
		fn, ok := decl.(*dst.FuncDecl)
		if !ok || fn.Name.Name != "f" || fn.Body == nil {
			continue
		}
		stmt := &dst.ExprStmt{X: &dst.CallExpr{Fun: dst.NewIdent("println"), Args: []dst.Expr{
			&dst.BasicLit{Kind: token.STRING, Value: `"woven"`},
		}}}
		fn.Body.List = append([]dst.Stmt{stmt}, fn.Body.List...)
		break
	}
	return dec, file, fset
}

// newTestAnnotator builds an annotator around a woven file whose modified bytes are written next
// to the input, like the injector does.
func newTestAnnotator(t *testing.T, dec *decorator.Decorator, file *dst.File) *annotator {
	t.Helper()
	return &annotator{
		dec:       dec,
		file:      file,
		filename:  "input.go",
		writtenAs: "input.edited.go",
		newRestorer: func(name string) *decorator.FileRestorer {
			return &decorator.FileRestorer{Restorer: decorator.NewRestorer(), Name: name}
		},
		postProcess: postProcessTest,
		anchors:     make(map[anchorKey]bool),
		genFilename: directiveFilename("input.edited.go", generatedFilename),
	}
}

// postProcessTest mirrors the injector's directive post-processing: `//line` directives only
// take effect in column one, and the printer indents decorations inside function bodies, so the
// leading white space ahead of a directive is removed before the bytes are verified or written.
func postProcessTest(src []byte) []byte {
	for i := 0; i < len(src); {
		slice := src[i:]
		trimmed := bytes.TrimLeft(slice, " \t")
		trimmedLen := len(trimmed)
		if trimmedLen != len(slice) && bytes.HasPrefix(trimmed, []byte("//line ")) {
			// This line has a line directive with leading white space: remove the white space so
			// the compiler does not ignore the directive.
			newEnd := i + trimmedLen
			copy(src[i:newEnd], trimmed)
			src = src[:newEnd]
		}

		lf := bytes.IndexByte(src[i:], '\n')
		if lf < 0 {
			break
		}
		i += lf + 1
	}
	return src
}

// formatForTest runs FormatFile on a woven fixture with the given pass limit, and returns the
// output bytes together with the file set the source was parsed in.
func formatForTest(t *testing.T, passes int) []byte {
	t.Helper()

	maxPasses = passes
	t.Cleanup(func() { maxPasses = 3 })

	dec, file, _ := wovenFile(t)
	out, err := FormatFile(Options{
		Decorator:   dec,
		File:        file,
		NewRestorer: newTestAnnotator(t, dec, file).newRestorer,
		WrittenAs:   "input.edited.go",
		PostProcess: postProcessTest,
	})
	require.NoError(t, err)
	require.NotEmpty(t, out)
	return out
}

// assertOriginalLines re-parses the output under the written path and verifies that each `probe()`
// call reports the line it has in the test source: line 4 in f, line 8 in g.
func assertOriginalLines(t *testing.T, out []byte) {
	t.Helper()
	if testing.Verbose() {
		println("===== OUTPUT =====")
		println(string(out))
		println("==================")
	}

	outFset := token.NewFileSet()
	outFile, err := parser.ParseFile(outFset, "input.edited.go", out, parser.ParseComments)
	require.NoError(t, err, "the output must parse")

	var got []int
	ast.Inspect(outFile, func(node ast.Node) bool {
		if call, ok := node.(*ast.CallExpr); ok {
			if fun, ok := call.Fun.(*ast.Ident); ok && fun.Name == "probe" {
				got = append(got, outFset.PositionFor(call.Pos(), true).Line)
			}
		}
		return true
	})
	assert.Equal(t, []int{4, 8}, got, "the original probe calls must report their source lines")
}

// TestFormatFileStableLayout checks the normal path: the loop converges within the default pass
// limit and the original code keeps its effective lines.
func TestFormatFileStableLayout(t *testing.T) {
	assertOriginalLines(t, formatForTest(t, 3))
}

// TestFormatFilePassLimit exercises the pass limit: with a single pass the loop cannot converge,
// so the dense fallback anchors every original node and the output is still correct. This also
// covers the loop exit that leads into the dense mode.
func TestFormatFilePassLimit(t *testing.T) {
	assertOriginalLines(t, formatForTest(t, 1))
}

// TestAnchorNoProgressBreak documents the condition of the no-progress break: when every reported
// need was already anchored in an earlier pass, anchor places nothing, and the loop breaks into
// the dense mode instead of spinning.
func TestAnchorNoProgressBreak(t *testing.T) {
	dec, file, _ := wovenFile(t)
	a := newTestAnnotator(t, dec, file)

	target := &dst.CallExpr{Fun: dst.NewIdent("println")}
	need := anchorNeed{
		dst:      target,
		token:    anchorPos,
		expected: token.Position{Filename: "input.go", Line: 4},
	}
	// The deduplication key carries the directive value: a line anchor's value is its expected
	// line, so the same need maps to the same key on every pass.
	a.anchors[anchorKey{node: need.dst, token: anchorPos, value: need.expected.Line}] = true

	assert.Zero(t, a.anchor([]anchorNeed{need}, false),
		"an anchor that is already in place must not be placed again")
}

// TestFallbackRender checks the measurement-free annotation: it needs no re-parse of its own
// output, it writes the base directive, and the original code keeps its effective lines even
// though the inserted statement shifts the layout.
func TestFallbackRender(t *testing.T) {
	dec, file, _ := wovenFile(t)
	a := newTestAnnotator(t, dec, file)

	out, err := a.fallbackRender()
	require.NoError(t, err)
	require.NotEmpty(t, out)
	assert.Equal(t, 1, bytes.Count(out, []byte("//line input.go:1\n")), "fallback must add its own base directive")
	assertOriginalLines(t, out)
}

// TestDegradedOutput checks that a verification failure never fails the build and never returns
// bytes with known mismatches: the measurement-free annotation is returned, which is the previous
// writer's behavior.
func TestDegradedOutput(t *testing.T) {
	dec, file, _ := wovenFile(t)
	a := newTestAnnotator(t, dec, file)
	a.seedBaseDirective()
	log := zerolog.Nop()

	out, err := a.degradedOutput(assert.AnError, &log)
	require.NoError(t, err)
	require.NotEmpty(t, out)
	assert.Contains(t, string(out), "//line input.go:1", "the fallback annotation must be used")
	assertOriginalLines(t, out)
}

// TestFormatFileVerificationFailureKeepsFallbackOutput proves end to end that a failure during the
// verify loop, after anchors were already placed, does not return the partial pass-1 bytes: the
// returned bytes come from the measurement-free annotation, so the original lines are correct.
// The failure is forced by poisoning the post-processing of the second render, which makes the
// re-parse of the printed bytes fail exactly the way an unforeseeable layout change would.
func TestFormatFileVerificationFailureKeepsFallbackOutput(t *testing.T) {
	cleanDec, cleanFile, _ := wovenFile(t)
	canonicalizer := canonicalizationVisitor{}
	dst.Walk(&canonicalizer, cleanFile)
	clean := newTestAnnotator(t, cleanDec, cleanFile)
	want, err := clean.fallbackRender()
	require.NoError(t, err)

	dec, file, _ := wovenFile(t)

	renders := 0
	out, err := FormatFile(Options{
		Decorator: dec,
		File:      file,
		NewRestorer: func(name string) *decorator.FileRestorer {
			return &decorator.FileRestorer{Restorer: decorator.NewRestorer(), Name: name}
		},
		WrittenAs: "input.edited.go",
		PostProcess: func(src []byte) []byte {
			renders++
			if renders == 2 {
				assert.Contains(t, string(src), "<generated>", "pass 1 must have placed anchors")
				// The second render's bytes must fail to re-parse.
				return []byte("this is not go source code")
			}
			return postProcessTest(src)
		},
	})
	require.NoError(t, err, "line information never fails the build")
	require.NotEmpty(t, out)
	assert.GreaterOrEqual(t, renders, 2, "the loop must have rendered at least twice")
	assert.NotContains(t, string(out), "this is not go source code", "the poisoned bytes must not be returned")
	assert.Equal(t, "//line input.go:1:1\n"+string(want), string(out), "fallback must not contain partial pass anchors")
	assertOriginalLines(t, out)
}

func TestDegradedOutputRestoresDecorationSlots(t *testing.T) {
	fixture := func() (*annotator, []anchorNeed) {
		dec, file, _ := wovenFile(t)
		fn := file.Decls[0].(*dst.FuncDecl)
		call := fn.Body.List[len(fn.Body.List)-1].(*dst.ExprStmt).X.(*dst.CallExpr)
		assign := &dst.AssignStmt{
			Lhs: []dst.Expr{dst.NewIdent("x")}, Tok: token.DEFINE,
			Rhs: []dst.Expr{&dst.BasicLit{Kind: token.INT, Value: "1"}},
		}
		fn.Body.List = append([]dst.Stmt{assign}, fn.Body.List...)
		empty := &dst.FuncDecl{
			Name: dst.NewIdent("empty"), Type: &dst.FuncType{Params: &dst.FieldList{}},
			Body: &dst.BlockStmt{},
		}
		file.Decls = append(file.Decls, empty)
		file.Decs.Start.Append("// original file comment")
		fn.Decs.Before = dst.None
		fn.Decs.Start.Append("// original function comment")
		call.Decs.Fun.Append("/* original function expression comment */")
		assign.Lhs[0].Decorations().End.Append("/* original operand comment */")
		fn.Body.List[len(fn.Body.List)-1].Decorations().End.Append("/* original statement comment */")
		empty.Body.Decs.Lbrace.Append("/* original empty body comment */")
		return newTestAnnotator(t, dec, file), []anchorNeed{
			{dst: fn, token: anchorPos},
			{dst: call, token: anchorLparen},
			{dst: assign, token: anchorTokPos},
			{dst: fn, token: anchorRbrace},
			{dst: fn.Body, token: anchorGenerated, inline: true},
			{dst: empty, token: anchorRbrace},
		}
	}
	clean, _ := fixture()
	want, err := clean.fallbackRender()
	require.NoError(t, err)

	a, needs := fixture()
	a.seedBaseDirective()
	for _, line := range []int{90, 91} {
		for _, need := range needs {
			pos := token.Position{Filename: "input.go", Line: line}
			if need.token == anchorPos || need.inline {
				need.expected = pos
				a.anchor([]anchorNeed{need}, false)
			} else {
				a.placeInlineAnchor(need, pos)
			}
		}
	}
	log := zerolog.Nop()
	out, err := a.degradedOutput(assert.AnError, &log)
	require.NoError(t, err)
	assert.Equal(t, "//line input.go:1:1\n"+string(want), string(out))
}

func TestFormatFileWrappedCallsConverge(t *testing.T) {
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, "input.go", `package p

import "fmt"

func f() {
	fmt.Println("first")
	fmt.Println("second")
}
`, parser.ParseComments)
	require.NoError(t, err)
	dec := decorator.NewDecorator(fset)
	file, err := dec.DecorateFile(parsed)
	require.NoError(t, err)
	fn := file.Decls[1].(*dst.FuncDecl)
	for _, stmt := range fn.Body.List {
		expr := stmt.(*dst.ExprStmt)
		expr.X = &dst.CallExpr{Fun: dst.NewIdent("wrap"), Args: []dst.Expr{expr.X}}
	}
	a := newTestAnnotator(t, dec, file)
	renders := 0
	out, err := FormatFile(Options{
		Decorator: dec, File: file, NewRestorer: a.newRestorer, WrittenAs: a.writtenAs,
		PostProcess: func(src []byte) []byte {
			renders++
			return postProcessTest(src)
		},
	})
	require.NoError(t, err)
	assert.LessOrEqual(t, renders, maxPasses, "wrapped calls must not enter dense fallback")
	assert.Contains(t, string(out), "package p\n\nimport", "dense fallback must not anchor the unchanged import")
	rendered, err := a.render()
	require.NoError(t, err)
	needs, err := a.inspect(rendered, false)
	require.NoError(t, err)
	assert.Empty(t, needs)
}

func TestFormatFileGeneratedReturnFuncLitConverges(t *testing.T) {
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, "input.go", `package p

type OriginalType int

func f() int {
	return int(OriginalType(0))
}
`, parser.ParseComments)
	require.NoError(t, err)
	dec := decorator.NewDecorator(fset)
	file, err := dec.DecorateFile(parsed)
	require.NoError(t, err)
	fn := file.Decls[1].(*dst.FuncDecl)
	originalCall := fn.Body.List[0].(*dst.ReturnStmt).Results[0].(*dst.CallExpr)
	originalType := originalCall.Args[0].(*dst.CallExpr).Fun
	fn.Body.List = []dst.Stmt{&dst.ReturnStmt{Results: []dst.Expr{&dst.CallExpr{
		Fun: &dst.FuncLit{
			Type: &dst.FuncType{
				Params:  &dst.FieldList{List: []*dst.Field{{Names: []*dst.Ident{dst.NewIdent("x")}, Type: originalType}}},
				Results: &dst.FieldList{List: []*dst.Field{{Type: dst.NewIdent("int")}}},
			},
			Body: &dst.BlockStmt{List: []dst.Stmt{&dst.ReturnStmt{Results: []dst.Expr{
				&dst.BasicLit{Kind: token.INT, Value: "1"},
			}}}},
		},
		Args: []dst.Expr{&dst.BasicLit{Kind: token.INT, Value: "0"}},
	}}}}
	a := newTestAnnotator(t, dec, file)
	renders := 0
	out, err := FormatFile(Options{
		Decorator: dec, File: file, NewRestorer: a.newRestorer, WrittenAs: a.writtenAs,
		PostProcess: func(src []byte) []byte {
			renders++
			return postProcessTest(src)
		},
	})
	require.NoError(t, err)
	outFset := token.NewFileSet()
	outFile, err := parser.ParseFile(outFset, a.writtenAs, out, parser.ParseComments)
	require.NoError(t, err, "the generated function literal must not split from return")
	outFn := outFile.Decls[1].(*ast.FuncDecl)
	outCall := outFn.Body.List[0].(*ast.ReturnStmt).Results[0].(*ast.CallExpr)
	outLit := outCall.Fun.(*ast.FuncLit)
	assert.Equal(t, a.genFilename, outFset.PositionFor(outLit.Body.Pos(), true).Filename)
	assert.Equal(t, "input.go", outFset.PositionFor(outLit.Type.Params.List[0].Type.Pos(), true).Filename)
	assert.LessOrEqual(t, renders, maxPasses, "the generated function literal must not enter fallback")
	rendered, err := a.render()
	require.NoError(t, err)
	needs, err := a.inspect(rendered, false)
	require.NoError(t, err)
	assert.Empty(t, needs)
}

func TestAnchorAttributionBoundaries(t *testing.T) {
	for _, interveningBoundary := range []bool{false, true} {
		t.Run(strconv.FormatBool(interveningBoundary), func(t *testing.T) {
			dec, file, _ := wovenFile(t)
			a := newTestAnnotator(t, dec, file)
			first, second := dst.NewIdent("first"), dst.NewIdent("second")
			needs := []anchorNeed{
				{dst: first, token: anchorGenerated, expected: token.Position{Filename: a.genFilename, Line: 1}, printedLine: 2, drifted: true},
				{dst: second, token: anchorGenerated, expected: token.Position{Filename: a.genFilename, Line: 1}, printedLine: 5, drifted: true},
			}
			if interveningBoundary {
				needs[1].boundary = 1
			} else {
				a.anchors[anchorKey{node: first, token: anchorGenerated, value: 1}] = true
			}
			expected := 1
			if interveningBoundary {
				expected = 2
			}
			assert.Equal(t, expected, a.anchor(needs, false))
			assert.NotEmpty(t, second.Decs.Start)
		})
	}
}

func TestFirstTokenOwner(t *testing.T) {
	outer, middle, leaf := &ast.CallExpr{}, &ast.SelectorExpr{}, &ast.Ident{Name: "leaf"}
	children := map[ast.Node]ast.Node{outer: middle, middle: leaf}
	for _, leafOriginal := range []bool{false, true} {
		resolve := func(node ast.Node) bool { return node != leaf || leafOriginal }
		child := func(node ast.Node) ast.Node { return children[node] }
		assert.Equal(t, leafOriginal, startsAtOriginalToken(outer, resolve, child))
		assert.Equal(t, !leafOriginal, firstTokenGenerated(outer, resolve, child))
	}
}

func TestPlaceInlineAnchorReplacesAndPrecedesLineComment(t *testing.T) {
	dec, file, _ := wovenFile(t)
	a := newTestAnnotator(t, dec, file)
	for _, empty := range []bool{false, true} {
		body := &dst.BlockStmt{}
		fn := &dst.FuncDecl{Body: body}
		slot := &body.Decs.Lbrace
		if !empty {
			stmt := &dst.ReturnStmt{}
			body.List = []dst.Stmt{stmt}
			slot = &stmt.Decs.End
		}
		slot.Append("// trailing comment")
		for _, line := range []int{20, 21} {
			a.placeInlineAnchor(anchorNeed{dst: fn, token: anchorRbrace}, token.Position{Filename: "input.go", Line: line})
		}
		assert.Equal(t, dst.Decorations{"/*line input.go:21*/", "// trailing comment"}, *slot)
	}
}

// TestPlaceInlineAnchorFollowsSameLineInputDirective checks the anchor lands after same-line
// input /*line*/ directives (which would otherwise override it), and before multi-line
// comments, line comments, and newlines.
func TestPlaceInlineAnchorFollowsSameLineInputDirective(t *testing.T) {
	dec, file, _ := wovenFile(t)
	a := newTestAnnotator(t, dec, file)
	for _, tc := range []struct {
		name string
		slot dst.Decorations
		want dst.Decorations
	}{
		{
			name: "after input directive",
			slot: dst.Decorations{"/*line input.go:50*/"},
			want: dst.Decorations{"/*line input.go:50*/", "/*line input.go:9*/"},
		},
		{
			name: "after input directive before comment",
			slot: dst.Decorations{"/*line input.go:50*/", "/* trailing */"},
			want: dst.Decorations{"/*line input.go:50*/", "/*line input.go:9*/", "/* trailing */"},
		},
		{
			name: "after input directive before multi-line comment",
			slot: dst.Decorations{"/*line input.go:50*/", "/* trailing", "comment */"},
			want: dst.Decorations{"/*line input.go:50*/", "/*line input.go:9*/", "/* trailing", "comment */"},
		},
		{
			name: "after two input directives",
			slot: dst.Decorations{"/*line input.go:50*/", "/*line input.go:51*/"},
			want: dst.Decorations{"/*line input.go:50*/", "/*line input.go:51*/", "/*line input.go:9*/"},
		},
		{
			name: "before line comment",
			slot: dst.Decorations{"// trailing comment"},
			want: dst.Decorations{"/*line input.go:9*/", "// trailing comment"},
		},
		{
			name: "before newline",
			slot: dst.Decorations{"\n"},
			want: dst.Decorations{"/*line input.go:9*/", "\n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slot := dst.Decorations(slices.Clone(tc.slot))
			assert.True(t, a.replaceInlineAnchor(&slot, token.Position{Filename: "input.go", Line: 9}))
			assert.Equal(t, tc.want, slot)
		})
	}
}

func TestDegradedOutputWithLicenseHeader(t *testing.T) {
	dec, file, _ := wovenFile(t)
	file.Decs.Start.Prepend("// Copyright example", "\n")
	a := newTestAnnotator(t, dec, file)
	a.seedBaseDirective()
	log := zerolog.Nop()
	out, err := a.degradedOutput(assert.AnError, &log)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(out, []byte("//line input.go:1:1\n")))
	assert.Contains(t, string(out), "// Copyright example")
	assertOriginalLines(t, out)
}

func TestAnchorInlineDeltaUsesTokenLine(t *testing.T) {
	dec, file, _ := wovenFile(t)
	a := newTestAnnotator(t, dec, file)
	call := &dst.CallExpr{Fun: dst.NewIdent("call")}
	next := &dst.ReturnStmt{}
	assert.Equal(t, 1, a.anchor([]anchorNeed{
		{dst: call, token: anchorLparen, expected: token.Position{Filename: "input.go", Line: 10}, printedLine: 5, carrierEndLine: 2, drifted: true},
		{dst: next, token: anchorPos, expected: token.Position{Filename: "input.go", Line: 11}, printedLine: 6, drifted: true},
	}, false))
	assert.Equal(t, dst.Decorations{"/*line input.go:7*/"}, call.Decs.Fun)
	assert.Empty(t, next.Decs.Start)
}

func TestFormatFileTrailingBlockCommentDeferredCaller(t *testing.T) {
	for _, closing := range []string{"comment */ }", "comment */\n}"} {
		t.Run(closing, func(t *testing.T) {
			source := "package main\nimport (\"fmt\"; \"runtime\")\nfunc f() {\n" +
				"defer func() { _, _, line, _ := runtime.Caller(1); fmt.Println(line) }() /* trailing\n middle\n" + closing + "\nfunc main() { f() }\n"
			fset := token.NewFileSet()
			parsed, err := parser.ParseFile(fset, "input.go", source, parser.ParseComments)
			require.NoError(t, err)
			want := fset.Position(parsed.Decls[1].(*ast.FuncDecl).Body.Rbrace).Line
			dec := decorator.NewDecorator(fset)
			file, err := dec.DecorateFile(parsed)
			require.NoError(t, err)
			fn := file.Decls[1].(*dst.FuncDecl)
			fn.Body.List = append([]dst.Stmt{&dst.ExprStmt{X: &dst.CallExpr{Fun: dst.NewIdent("println")}}}, fn.Body.List...)
			a := newTestAnnotator(t, dec, file)
			renders := 0
			out, err := FormatFile(Options{
				Decorator: dec, File: file, NewRestorer: a.newRestorer, WrittenAs: a.writtenAs,
				PostProcess: func(src []byte) []byte { renders++; return postProcessTest(src) },
			})
			require.NoError(t, err)
			assert.LessOrEqual(t, renders, maxPasses, "trailing comments must not force dense fallback")
			path := filepath.Join(t.TempDir(), "main.go")
			require.NoError(t, os.WriteFile(path, out, 0o600))
			output, err := exec.Command("go", "run", path).Output()
			require.NoError(t, err, "%s", out)
			assert.Equal(t, strconv.Itoa(want)+"\n", string(output), "%s", out)
		})
	}
}

func TestFormatFileRelativeDirectiveBeforeRbrace(t *testing.T) {
	// Go 1.26 and earlier keep relative directive file names literal, and the woven output must
	// do the same so runtime.Caller matches a plain build. Go 1.27 and later resolve them
	// against the containing file's directory, and the preserved directive is rebased against
	// the input file so the resolved path does not depend on the build directory.
	for _, mode := range []struct {
		toolchain string
		wantName  func(root string) string
	}{
		{toolchain: "go1.26.11", wantName: func(string) string { return "other.go" }},
		{toolchain: "go1.27.4", wantName: func(root string) string { return filepath.Join(root, "src", "other.go") }},
	} {
		t.Run(mode.toolchain, func(t *testing.T) {
			for i, body := range []string{"", "/* trailing */", "/* trailing\ncomment */", "println()", "println() /* trailing */", "println() /* trailing\ncomment */"} {
				for _, directive := range []string{"//line other.go:1", "//line other.go:1:3", "//line other.go:99", "/*line other.go:99*/", "//line other.go:99:3", "/*line other.go:99:3*/"} {
					t.Run(strconv.Itoa(i)+directive, func(t *testing.T) {
						root := t.TempDir()
						filename := filepath.Join(root, "src", "input.go")
						writtenAs := filepath.Join(root, "build", "out.go")
						fset := token.NewFileSet()
						parsed, err := parser.ParseFile(fset, filename, "package p\nfunc f() {"+body+"\n"+directive+"\n}\n", parser.ParseComments)
						require.NoError(t, err)
						want := fset.Position(parsed.Decls[0].(*ast.FuncDecl).Body.Rbrace)
						dec := decorator.NewDecorator(fset)
						file, err := dec.DecorateFile(parsed)
						require.NoError(t, err)
						a := newTestAnnotator(t, dec, file)
						renders := 0
						out, err := FormatFile(Options{
							Decorator: dec, File: file, NewRestorer: a.newRestorer, WrittenAs: writtenAs,
							ToolchainVersion: mode.toolchain,
							PostProcess:      func(src []byte) []byte { renders++; return postProcessTest(src) },
						})
						require.NoError(t, err)
						assert.LessOrEqual(t, renders, maxPasses, "relative input directives must not force dense fallback")
						outFset := token.NewFileSet()
						outFile, err := parser.ParseFile(outFset, writtenAs, out, parser.ParseComments)
						require.NoError(t, err)
						got := outFset.Position(outFile.Decls[0].(*ast.FuncDecl).Body.Rbrace)
						if version.Compare(mode.toolchain, "go1.27") < 0 {
							// This toolchain keeps directive file names literal: map the parser-resolved
							// name back to the literal form the compiler records.
							got.Filename = directiveNamesOf(outFset, outFile).
								NameAt(outFile.Decls[0].(*ast.FuncDecl).Body.Rbrace, got.Filename)
						}
						assert.Equal(t, mode.wantName(root), got.Filename, "%s", out)
						assert.Equal(t, want.Line, got.Line, "%s", out)
					})
				}
			}
		})
	}
	// Standalone /*line other.go:1*/ before closing brace has value < 1: the relative path
	// must still resolve without emitting an invalid line number.
	for _, mode := range []struct {
		toolchain string
		wantName  func(root string) string
	}{
		{toolchain: "go1.26.11", wantName: func(string) string { return "other.go" }},
		{toolchain: "go1.27.4", wantName: func(root string) string { return filepath.Join(root, "src", "other.go") }},
	} {
		t.Run("inline/*line_other.go:1*/"+mode.toolchain, func(t *testing.T) {
			root := t.TempDir()
			filename := filepath.Join(root, "src", "input.go")
			writtenAs := filepath.Join(root, "build", "out.go")
			fset := token.NewFileSet()
			parsed, err := parser.ParseFile(fset, filename, "package p\nfunc f() {\nprintln()\n/*line other.go:1*/\n}\n", parser.ParseComments)
			require.NoError(t, err)
			dec := decorator.NewDecorator(fset)
			file, err := dec.DecorateFile(parsed)
			require.NoError(t, err)
			a := newTestAnnotator(t, dec, file)
			out, err := FormatFile(Options{
				Decorator: dec, File: file, NewRestorer: a.newRestorer, WrittenAs: writtenAs,
				ToolchainVersion: mode.toolchain,
				PostProcess:      postProcessTest,
			})
			require.NoError(t, err)
			assert.NotContains(t, string(out), ":0*/")
			outFset := token.NewFileSet()
			outFile, err := parser.ParseFile(outFset, writtenAs, out, parser.ParseComments)
			require.NoError(t, err)
			got := outFset.Position(outFile.Decls[0].(*ast.FuncDecl).Body.Rbrace)
			if version.Compare(mode.toolchain, "go1.27") < 0 {
				// This toolchain keeps directive file names literal: map the parser-resolved name
				// back to the literal form the compiler records.
				got.Filename = directiveNamesOf(outFset, outFile).
					NameAt(outFile.Decls[0].(*ast.FuncDecl).Body.Rbrace, got.Filename)
			}
			assert.Equal(t, mode.wantName(root), got.Filename, "%s", out)
		})
	}
	// Non-directive line comments ending in */ or with line < 1 must not be rewritten.
	dec, file, _ := wovenFile(t)
	a := newTestAnnotator(t, dec, file)
	a.literalDirectives = false
	assert.Equal(t, "//line foo:1*/", a.resolveInputDirective("//line foo:1*/"))
	assert.Equal(t, "//line foo:0", a.resolveInputDirective("//line foo:0"))
}

func TestFormatFileShiftedSignatureConverges(t *testing.T) {
	for _, result := range []string{"error", "(int, error)"} {
		t.Run(result, func(t *testing.T) {
			fset := token.NewFileSet()
			parsed, err := parser.ParseFile(fset, "input.go", "package p\nfunc f(\n x int,\n) "+result+" { panic(x) }\n", parser.ParseComments)
			require.NoError(t, err)
			dec := decorator.NewDecorator(fset)
			file, err := dec.DecorateFile(parsed)
			require.NoError(t, err)
			fn := file.Decls[0].(*dst.FuncDecl)
			field := &dst.Field{Names: []*dst.Ident{dst.NewIdent("added")}, Type: dst.NewIdent("int")}
			field.Decs.Before, field.Decs.After = dst.NewLine, dst.NewLine
			fn.Type.Params.List = append(fn.Type.Params.List, field)
			a := newTestAnnotator(t, dec, file)
			renders := 0
			out, err := FormatFile(Options{
				Decorator: dec, File: file, NewRestorer: a.newRestorer, WrittenAs: a.writtenAs,
				PostProcess: func(src []byte) []byte { renders++; return postProcessTest(src) },
			})
			require.NoError(t, err)
			assert.LessOrEqual(t, renders, maxPasses, "shifted signatures must not force dense fallback")
			outFset := token.NewFileSet()
			outFile, err := parser.ParseFile(outFset, a.writtenAs, out, parser.ParseComments)
			require.NoError(t, err)
			originalResults := parsed.Decls[0].(*ast.FuncDecl).Type.Results.List
			printedResults := outFile.Decls[0].(*ast.FuncDecl).Type.Results.List
			for i, field := range originalResults {
				want := fset.Position(field.Type.Pos())
				got := outFset.Position(printedResults[i].Type.Pos())
				assert.Equal(t, want.Filename, got.Filename)
				assert.Equal(t, want.Line, got.Line)
			}
			for _, group := range outFile.Comments {
				for _, comment := range group.List {
					if strings.HasPrefix(comment.Text, "//line ") {
						assert.Equal(t, 1, outFset.PositionFor(comment.Pos(), false).Column, "inert directive: %s", out)
					}
				}
			}
		})
	}
}

// deferredCallerSource builds a program whose deferred runtime.Caller(1) reports the effective
// position of f's closing brace, with the given text at the end of f's body.
func deferredCallerSource(bodyEnd string) string {
	return "package main\n" +
		"import (\"fmt\"; \"runtime\"; \"strconv\")\n" +
		"func g() { _, file, line, _ := runtime.Caller(1); fmt.Println(file + \":\" + strconv.Itoa(line)) }\n" +
		"func f() {\ndefer g()\n" + bodyEnd + "\n}\n" +
		"func main() { f() }\n"
}

// runWoven decorates the source, inserts a generated statement at the top of f's body, formats it
// with FormatFile, and runs both the plain and the woven program with `go run`, whose outputs
// must be identical: weaving must not change the file name or the line number the compiler
// records for the deferred caller.
func runWoven(t *testing.T, source string, opts func(*Options)) string {
	t.Helper()
	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	filename := filepath.Join(srcDir, "main.go")
	require.NoError(t, os.MkdirAll(srcDir, 0o755))
	require.NoError(t, os.WriteFile(filename, []byte(source), 0o600))

	plainOutput, err := exec.Command("go", "run", filename).Output()
	require.NoError(t, err, "plain build must run")

	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, filename, source, parser.ParseComments)
	require.NoError(t, err)
	dec := decorator.NewDecorator(fset)
	file, err := dec.DecorateFile(parsed)
	require.NoError(t, err)
	fn := file.Decls[2].(*dst.FuncDecl)
	fn.Body.List = append([]dst.Stmt{&dst.ExprStmt{X: &dst.CallExpr{Fun: dst.NewIdent("println")}}}, fn.Body.List...)
	writtenAs := filepath.Join(root, "build", "main.go")
	options := Options{
		Decorator: dec, File: file, NewRestorer: newTestAnnotator(t, dec, file).newRestorer,
		WrittenAs: writtenAs, PostProcess: postProcessTest,
	}
	if opts != nil {
		opts(&options)
	}
	out, err := FormatFile(options)
	require.NoError(t, err)
	buildDir := filepath.Dir(writtenAs)
	require.NoError(t, os.MkdirAll(buildDir, 0o755))
	require.NoError(t, os.WriteFile(writtenAs, out, 0o600))
	wovenOutput, err := exec.Command("go", "run", writtenAs).Output()
	require.NoError(t, err, "woven build must run: %s", out)
	assert.Equal(t, string(plainOutput), string(wovenOutput), "woven positions must match the plain build: %s", out)
	return string(wovenOutput)
}

// TestDeferredCallerRelativeDirectiveMatchesPlainBuild runs the deferred-caller probe on the
// running toolchain: go/parser alone does not catch the Go 1.26 difference between the file name
// the compiler records for a relative `//line` directive and the name the parser resolves.
func TestDeferredCallerRelativeDirectiveMatchesPlainBuild(t *testing.T) {
	output := runWoven(t, deferredCallerSource("//line other.go:99"), nil)
	if version.Compare(runtime.Version(), "go1.27") < 0 {
		assert.Equal(t, "other.go:99\n", output)
	} else {
		assert.Contains(t, output, "src/other.go:99\n")
	}
}

// TestDeferredCallerInlineDirectiveAfterInputDirective covers a one-line function body with a
// trailing inline directive: weaving expands the body across lines, and the anchor must be placed
// after same-line input directives so the directive cannot override it or force dense fallback.
func TestDeferredCallerInlineDirectiveAfterInputDirective(t *testing.T) {
	other := filepath.Join(t.TempDir(), "other.go")
	for _, tc := range []struct {
		name   string
		source string
	}{
		{
			name: "one-line body with inline directive",
			source: "package main\n" +
				"import (\"fmt\"; \"runtime\"; \"strconv\")\n" +
				"func g() { _, file, line, _ := runtime.Caller(1); fmt.Println(file + \":\" + strconv.Itoa(line)) }\n" +
				"func f() { defer g() /*line " + other + ":50*/ }\n" +
				"func main() { f() }\n",
		},
		{
			name: "one-line body with comment before inline directive",
			source: "package main\n" +
				"import (\"fmt\"; \"runtime\"; \"strconv\")\n" +
				"func g() { _, file, line, _ := runtime.Caller(1); fmt.Println(file + \":\" + strconv.Itoa(line)) }\n" +
				"func f() { defer g() /* note */ /*line " + other + ":50*/ }\n" +
				"func main() { f() }\n",
		},
		{
			name:   "multi-line body with inline directive",
			source: deferredCallerSource("println() /*line " + other + ":50*/"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			renders := 0
			runWoven(t, tc.source, func(o *Options) {
				o.PostProcess = func(src []byte) []byte { renders++; return postProcessTest(src) }
			})
			assert.LessOrEqual(t, renders, maxPasses, "trailing inline directive must not force dense fallback")
		})
	}
}

func TestFallbackRenderRelativeDirective(t *testing.T) {
	for _, toolchain := range []string{"go1.26.11", "go1.27.4"} {
		t.Run(toolchain, func(t *testing.T) {
			root := t.TempDir()
			filename := filepath.Join(root, "src", "input.go")
			fset := token.NewFileSet()
			parsed, err := parser.ParseFile(fset, filename, "package p\nfunc f() {\n//line other.go:99\nprintln()\n}\n", parser.ParseComments)
			require.NoError(t, err)
			dec := decorator.NewDecorator(fset)
			file, err := dec.DecorateFile(parsed)
			require.NoError(t, err)
			a := newTestAnnotator(t, dec, file)
			a.filename = filename
			a.inputPath = filename
			a.writtenAs = filepath.Join(root, "build", "out.go")
			a.literalDirectives = keepsLiteralDirectiveNames(toolchain)
			a.srcNames = LiteralNamesOf(fset, parsed, toolchain)
			out, err := a.fallbackRender()
			require.NoError(t, err)
			outFset := token.NewFileSet()
			outFile, err := parser.ParseFile(outFset, a.writtenAs, out, parser.ParseComments)
			require.NoError(t, err)
			pos := outFile.Decls[0].(*ast.FuncDecl).Body.List[0].Pos()
			got := outFset.Position(pos)
			wantName := filepath.Join(root, "src", "other.go")
			if a.literalDirectives {
				got.Filename = directiveNamesOf(outFset, outFile).NameAt(pos, got.Filename)
				wantName = "other.go"
			}
			assert.Equal(t, wantName, got.Filename, "%s", out)
			assert.Equal(t, 99, got.Line, "%s", out)
		})
	}
}

func TestFallbackRenderConsumedRelativeLeadingDirective(t *testing.T) {
	for _, toolchain := range []string{"go1.26.11", "go1.27.4"} {
		t.Run(toolchain, func(t *testing.T) {
			root := t.TempDir()
			inputPath := filepath.Join(root, "probe", "input.go")
			fset := token.NewFileSet()
			parsed, err := parser.ParseFile(fset, "sub/orig.go", "package p\n\nfunc f1() { println() }\n//line other.go:99\nfunc f2() { println() }\n", parser.ParseComments)
			require.NoError(t, err)
			dec := decorator.NewDecorator(fset)
			file, err := dec.DecorateFile(parsed)
			require.NoError(t, err)
			a := newTestAnnotator(t, dec, file)
			a.filename = "sub/orig.go"
			a.inputPath = inputPath
			a.writtenAs = filepath.Join(root, "build", "out.go")
			a.literalDirectives = keepsLiteralDirectiveNames(toolchain)
			a.srcNames = LiteralNamesOf(fset, parsed, toolchain)
			out, err := a.fallbackRender()
			require.NoError(t, err)
			outFset := token.NewFileSet()
			outFile, err := parser.ParseFile(outFset, a.writtenAs, out, parser.ParseComments)
			require.NoError(t, err)
			names := LiteralNamesOf(outFset, outFile, toolchain)

			pos1 := outFile.Decls[0].(*ast.FuncDecl).Body.List[0].Pos()
			got1 := outFset.Position(pos1)
			got1.Filename = names.NameAt(pos1, got1.Filename)
			pos2 := outFile.Decls[1].(*ast.FuncDecl).Body.List[0].Pos()
			got2 := outFset.Position(pos2)
			got2.Filename = names.NameAt(pos2, got2.Filename)

			want1, want2 := filepath.Join(root, "probe", "sub", "orig.go"), filepath.Join(root, "probe", "other.go")
			if a.literalDirectives {
				want1, want2 = "sub/orig.go", "other.go"
			}
			assert.Equal(t, want1, got1.Filename, "%s", out)
			assert.Equal(t, 3, got1.Line, "%s", out)
			assert.Equal(t, want2, got2.Filename, "%s", out)
			assert.Equal(t, 99, got2.Line, "%s", out)
		})
	}
}

func TestMixedToolchainRelativeDirective(t *testing.T) {
	for _, toolchain := range slices.Compact([]string{"go1.26.11", runtime.Version(), "go1.27.4"}) {
		t.Run(toolchain, func(t *testing.T) {
			if toolchain != runtime.Version() {
				t.Setenv("GOTOOLCHAIN", toolchain)
				t.Setenv("GOPROXY", "off")
				if out, err := exec.Command("go", "env", "GOVERSION").CombinedOutput(); err != nil {
					t.Skipf("alternate toolchain is not cached: %s: %s", err, out)
				}
			}
			output := runWoven(t, deferredCallerSource("//line other.go:99"), func(o *Options) {
				o.ToolchainVersion = toolchain
			})
			if keepsLiteralDirectiveNames(toolchain) {
				assert.Equal(t, "other.go:99\n", output)
			} else {
				assert.Contains(t, output, "src/other.go:99\n")
			}
		})
	}
}

func TestLiteralNamesOfToolchainVersion(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "/src/input.go", "package p\n//line other.go:99\nfunc f() {}\n", parser.ParseComments)
	require.NoError(t, err)
	pos := file.Decls[0].Pos()
	name := fset.Position(pos).Filename
	assert.Equal(t, "other.go", LiteralNamesOf(fset, file, "go1.26.11").NameAt(pos, name))
	assert.Equal(t, name, LiteralNamesOf(fset, file, "go1.27.4").NameAt(pos, name))
}

func TestGeneratedImportsNoRedundantDirective(t *testing.T) {
	fset := token.NewFileSet()
	src := "package p\n\nimport (\n\t\"fmt\"\n\n\t\"google.golang.org/grpc\"\n)\n\nfunc f() { fmt.Println(grpc.Version) }\n"
	parsed, err := parser.ParseFile(fset, "input.go", src, parser.ParseComments)
	require.NoError(t, err)
	dec := decorator.NewDecorator(fset)
	file, err := dec.DecorateFile(parsed)
	require.NoError(t, err)

	impDecl := file.Decls[0].(*dst.GenDecl)
	impDecl.Specs = append(impDecl.Specs,
		&dst.ImportSpec{
			Name: dst.NewIdent("__orchestrion_grpctrace"),
			Path: &dst.BasicLit{Kind: token.STRING, Value: `"github.com/DataDog/dd-trace-go/contrib/google.golang.org/grpc/v2"`},
		},
		&dst.ImportSpec{
			Name: dst.NewIdent("__orchestrion_slices"),
			Path: &dst.BasicLit{Kind: token.STRING, Value: `"slices"`},
		},
	)

	out, err := FormatFile(Options{
		Decorator: dec,
		File:      file,
		NewRestorer: func(name string) *decorator.FileRestorer {
			return &decorator.FileRestorer{Restorer: decorator.NewRestorer(), Name: name}
		},
		WrittenAs:   "input.edited.go",
		PostProcess: postProcessTest,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(out), "//line <generated>:1"), "consecutive generated imports must share one generated directive:\n%s", out)
	assert.NotContains(t, string(out), "//line input.go:6", "original import must not drift:\n%s", out)
}

func TestConsumedRelativeBaseDirective(t *testing.T) {
	root := t.TempDir()
	inputPath := filepath.Join(root, "src", "input.go")
	for _, tc := range []struct {
		name      string
		toolchain string
		writtenAs string
		wantFile  string
	}{
		{
			name:      "go1.26 keeps consumed relative directive literal",
			toolchain: "go1.26.11",
			writtenAs: filepath.Join(root, "build", "input.edited.go"),
			wantFile:  "orig.go",
		},
		{
			name:      "go1.27 rebases consumed relative directive across build dir",
			toolchain: "go1.27.4",
			writtenAs: filepath.Join(root, "build", "input.edited.go"),
			wantFile:  filepath.Join(root, "src", "orig.go"),
		},
		{
			name:      "go1.27 stabilizes consumed relative directive in same dir",
			toolchain: "go1.27.4",
			writtenAs: filepath.Join(root, "src", "input.edited.go"),
			wantFile:  filepath.Join(root, "src", "orig.go"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			parsed, err := parser.ParseFile(fset, "orig.go", "package p\n\nfunc f() { println() }\n", parser.ParseComments)
			require.NoError(t, err)
			dec := decorator.NewDecorator(fset)
			file, err := dec.DecorateFile(parsed)
			require.NoError(t, err)
			fn := file.Decls[0].(*dst.FuncDecl)
			fn.Body.List = append([]dst.Stmt{&dst.ExprStmt{X: &dst.CallExpr{Fun: dst.NewIdent("println")}}}, fn.Body.List...)

			out, err := FormatFile(Options{
				Decorator: dec,
				File:      file,
				NewRestorer: func(name string) *decorator.FileRestorer {
					return &decorator.FileRestorer{Restorer: decorator.NewRestorer(), Name: name}
				},
				WrittenAs:        tc.writtenAs,
				PostProcess:      postProcessTest,
				ToolchainVersion: tc.toolchain,
				InputPath:        inputPath,
			})
			require.NoError(t, err)

			outFset := token.NewFileSet()
			outFile, err := parser.ParseFile(outFset, tc.writtenAs, out, parser.ParseComments)
			require.NoError(t, err)
			names := LiteralNamesOf(outFset, outFile, tc.toolchain)
			outFn := outFile.Decls[0].(*ast.FuncDecl)
			pos := outFn.Body.List[1].Pos()
			got := outFset.PositionFor(pos, true)
			got.Filename = names.NameAt(pos, got.Filename)
			assert.Equal(t, tc.wantFile, got.Filename)
			assert.Equal(t, 3, got.Line)
			rbrace := outFset.PositionFor(outFn.Body.Rbrace, true)
			assert.Equal(t, 3, rbrace.Line)
		})
	}
}

func TestConsumedLeadingDirectiveWithLaterRelativeDirectiveMatchesPlainBuild(t *testing.T) {
	root := t.TempDir()
	probeDir := filepath.Join(root, "probe")
	inputPath := filepath.Join(probeDir, "main.go")
	body := "package main\n" +
		"import (\"fmt\"; \"runtime\"; \"strconv\")\n" +
		"func report() { _, file, line, _ := runtime.Caller(1); fmt.Println(file + \":\" + strconv.Itoa(line)) }\n" +
		"func f1() { report() }\n" +
		"//line inherited.go:99\n" +
		"func f2() { report() }\n" +
		"//line :120:1\n" +
		"func f3() { report() }\n" +
		"func main() { f1(); f2(); f3() }\n"
	fullSource := "//line sub/orig.go:1:1\n" + body
	require.NoError(t, os.MkdirAll(probeDir, 0o755))
	require.NoError(t, os.WriteFile(inputPath, []byte(fullSource), 0o600))

	plainOutput, err := exec.Command("go", "run", inputPath).Output()
	require.NoError(t, err, "plain build must run")

	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, "sub/orig.go", body, parser.ParseComments)
	require.NoError(t, err)
	dec := decorator.NewDecorator(fset)
	file, err := dec.DecorateFile(parsed)
	require.NoError(t, err)
	for _, idx := range []int{2, 3, 4} {
		fn := file.Decls[idx].(*dst.FuncDecl)
		fn.Body.List = append([]dst.Stmt{&dst.ExprStmt{X: &dst.CallExpr{Fun: dst.NewIdent("println")}}}, fn.Body.List...)
	}

	writtenAs := filepath.Join(root, "build", "main.go")
	out, err := FormatFile(Options{
		Decorator:   dec,
		File:        file,
		NewRestorer: newTestAnnotator(t, dec, file).newRestorer,
		WrittenAs:   writtenAs,
		PostProcess: postProcessTest,
		InputPath:   inputPath,
	})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(writtenAs), 0o755))
	require.NoError(t, os.WriteFile(writtenAs, out, 0o600))

	wovenOutput, err := exec.Command("go", "run", writtenAs).Output()
	require.NoError(t, err, "woven build must run:\n%s", out)
	assert.Equal(t, string(plainOutput), string(wovenOutput), "woven positions must match plain build:\n%s", out)
	if keepsLiteralDirectiveNames("") {
		assert.Equal(t, "sub/orig.go:4\ninherited.go:99\ninherited.go:120\n", string(wovenOutput))
	} else {
		assert.Equal(t,
			filepath.ToSlash(filepath.Join(probeDir, "sub", "orig.go"))+":4\n"+
				filepath.ToSlash(filepath.Join(probeDir, "inherited.go"))+":99\n"+
				filepath.ToSlash(filepath.Join(probeDir, "inherited.go"))+":120\n",
			string(wovenOutput),
		)
	}
}
