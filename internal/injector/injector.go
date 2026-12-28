// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

// Package injector provides a facility to inject code into go programs, either
// in source (intended to be checked in by the user) or at compilation time
// (via `-toolexec`).
package injector

import (
	gocontext "context"
	"errors"
	"fmt"
	"go/importer"
	"go/token"
	"go/types"
	"sync"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/DataDog/orchestrion/internal/injector/aspect"
	"github.com/DataDog/orchestrion/internal/injector/aspect/advice"
	"github.com/DataDog/orchestrion/internal/injector/aspect/context"
	"github.com/DataDog/orchestrion/internal/injector/parse"
	"github.com/DataDog/orchestrion/internal/injector/typed"
	"github.com/dave/dst"
	"github.com/dave/dst/decorator"
	"github.com/dave/dst/decorator/resolver"
	"github.com/dave/dst/decorator/resolver/gotypes"
	"github.com/dave/dst/dstutil"
	"github.com/rs/zerolog"
)

type (
	// Injector injects go code into a specific Go package.
	Injector struct {
		// ImportPath is the import path of the package that will be injected.
		ImportPath string
		// Name is the name of the package that will be injected. If blank, it will be determined from parsing source files.
		Name string
		// GoVersion is the go runtime version required by this package. If blank, no go runtime compatibility will be
		// asserted.
		GoVersion string
		// ToolchainVersion is the version of the compiler that will compile the modified files.
		ToolchainVersion string
		// TestMain must be set to true when injecting into the generated test main package.
		TestMain bool

		// ImportMap is a map of import paths to their respective .a archive file. Without transitive dependencies
		ImportMap map[string]string

		// ModifiedFile is called to determine the output file name for a modified file. If nil, the input file is modified
		// in-place.
		ModifiedFile func(string) string
		// Lookup is a function that resolves an imported package's export data.
		Lookup importer.Lookup
		// ResolvePackageName optionally returns a package's declared name directly
		// without decoding full export data.
		ResolvePackageName func(path string) (string, error)
		// RootConfig is the root configuration value to use.
		RootConfig map[string]string

		// restorerResolver is used to restore modified files. It's created on-demand then re-used.
		restorerResolver resolver.RestorerResolver
	}

	// InjectedFile contains information about a modified file. It can be used to update compilation instructions.
	InjectedFile struct {
		// References holds new references created while injecting the package, if any.
		References typed.ReferenceMap
		// Filename is the name of the file that needs to be compiled in place of the original one. It may be identical to
		// the input file if the Injector.ModifiedFile function is nil or returns identity.
		Filename string
	}

	parameters struct {
		Decorator *decorator.Decorator
		File      *dst.File
		TypeInfo  types.Info
		Importer  types.Importer
		Aspects   []*aspect.Aspect
	}

	wovenFile struct {
		InjectedFile
		Modified  bool
		GoLang    context.GoLangVersion
		tree      *dst.File
		decorator *decorator.Decorator
		err       error
	}
)

// InjectFiles performs injections on the specified files. All provided file paths must belong to the import path set on
// the receiving Injector. The method returns a map that associates the original source file path to the modified file
// information. It does not contain entries for unmodified files.
func (i *Injector) InjectFiles(ctx gocontext.Context, files []string, aspects []*aspect.Aspect) (_ map[string]InjectedFile, _ context.GoLangVersion, err error) {
	span, ctx := tracer.StartSpanFromContext(ctx, "InjectFiles",
		tracer.ServiceName("github.com/DataDog/orchestrion/internal/injector"),
		tracer.ResourceName(i.ImportPath),
	)
	defer func() { span.Finish(tracer.WithError(err)) }()

	if err := i.validate(); err != nil {
		return nil, context.GoLangVersion{}, err
	}

	log := zerolog.Ctx(ctx)
	aspects = i.packageFilterAspects(aspects)

	fset := token.NewFileSet()
	parser := parse.NewParser(fset, len(files))
	parsedFiles, err := parser.ParseFiles(ctx, files, aspects)
	if err != nil {
		return nil, context.GoLangVersion{}, err
	}

	if len(parsedFiles) == 0 {
		log.Debug().Str("import-path", i.ImportPath).Msg("No files to inject in package after filtering on imports and files")
		return nil, context.GoLangVersion{}, nil
	}

	typeCheckRes, err := i.typeCheck(ctx, fset, parsedFiles)
	if errors.Is(err, typeCheckingError{}) {
		// We don't want to fail here on type-checking errors... Instead do nothing and let the standard
		// go compiler/toolchain surface the error to the user in a canonical way.
		log.Warn().Str("import-path", i.ImportPath).Err(err).Msg("Skipping injectrion due to type checking error")
		return nil, context.GoLangVersion{}, nil
	} else if err != nil {
		return nil, context.GoLangVersion{}, err
	}

	if lr, ok := i.restorerResolver.(*lookupResolver); ok {
		lr.setImporter(typeCheckRes.Importer)
	}

	woven, names := i.weaveFiles(ctx, fset, parsedFiles, typeCheckRes)
	var wg sync.WaitGroup
	for idx := range woven {
		file := &woven[idx]
		if file.tree != nil {
			wg.Go(func() { file.err = i.finishFile(ctx, parsedFiles[idx].Name, file, names) })
		}
	}
	wg.Wait()

	modified := make(map[string]InjectedFile)
	var goLang context.GoLangVersion
	var errs []error
	for idx, file := range woven {
		if file.err != nil {
			errs = append(errs, file.err)
		} else if file.Modified {
			modified[parsedFiles[idx].Name] = file.InjectedFile
			goLang.SetAtLeast(file.GoLang)
		}
	}
	return modified, goLang, errors.Join(errs...)
}

func (i *Injector) weaveFiles(ctx gocontext.Context, fset *token.FileSet, files []parse.File, checked typeCheckResult) ([]wovenFile, typed.PackageNames) {
	woven := make([]wovenFile, len(files))
	var wg sync.WaitGroup
	for idx, file := range files {
		if len(file.Aspects) == 0 {
			continue
		}
		wg.Go(func() {
			dec := decorator.NewDecoratorWithImports(fset, i.ImportPath, gotypes.New(checked.Uses))
			tree, err := dec.DecorateFile(file.AstFile)
			if err != nil {
				woven[idx].err = err
				return
			}
			woven[idx], err = i.applyAspects(ctx, parameters{
				Decorator: dec,
				File:      tree,
				TypeInfo:  checked.Info,
				Importer:  checked.Importer,
				Aspects:   file.Aspects,
			})
			if err != nil {
				woven[idx].err = fmt.Errorf("%q: %w", file.Name, err)
			}
		})
	}
	wg.Wait()

	names := make(typed.PackageNames)
	for _, file := range woven {
		if file.tree != nil {
			names.AddDeclarations(file.tree.Decls)
		}
	}
	return woven, names
}

func (i *Injector) finishFile(ctx gocontext.Context, input string, file *wovenFile, names typed.PackageNames) error {
	if file.tree == nil {
		return nil
	}
	if file.References.AddSyntheticImports(file.tree, names) {
		file.Modified = true
	}
	if file.Modified {
		filename, err := i.writeModifiedFile(ctx, input, file.decorator, file.tree)
		if err != nil {
			return err
		}
		file.Filename = filename
	}
	return nil
}

func (i *Injector) validate() error {
	var err error
	if i.ImportPath == "" {
		err = errors.Join(err, fmt.Errorf("invalid %T: missing ImportPath", i))
	}
	if i.Lookup == nil {
		err = errors.Join(err, fmt.Errorf("invalid %T: missing Lookup", i))
	}

	// Initialize the restorerResolver field, too...
	i.restorerResolver = &lookupResolver{
		lookup:      i.Lookup,
		resolveName: i.ResolvePackageName,
	}

	return err
}

func (i *Injector) applyAspects(ctx gocontext.Context, params parameters) (wovenFile, error) {
	span, ctx := tracer.StartSpanFromContext(ctx, "Injector.injectFile",
		tracer.ResourceName(params.Decorator.Filenames[params.File]),
	)
	defer span.Finish()

	var (
		chain      *context.NodeChain
		modified   bool
		references = typed.NewReferenceMap(params.Decorator.Ast.Nodes, params.TypeInfo.Scopes)
		err        error
	)

	pre := func(csor *dstutil.Cursor) bool {
		if err != nil || csor.Node() == nil || isIgnored(ctx, csor.Node()) {
			return false
		}

		root := chain == nil
		chain = chain.Child(csor)
		if root {
			chain.SetConfig(i.RootConfig)
		}
		return true
	}

	var minGoLang context.GoLangVersion
	post := func(csor *dstutil.Cursor) bool {
		// Pop the ancestry stack now that we're done with this node.
		defer func() {
			old := chain
			chain = chain.Parent()
			old.Release()
		}()

		var changed bool
		ctx := chain.Context(ctx, context.ContextArgs{
			Cursor:       csor,
			ImportPath:   params.Decorator.Path,
			File:         params.File,
			RefMap:       &references,
			SourceParser: params.Decorator,
			MinGoLang:    &minGoLang,
			TestMain:     i.TestMain,
			TypeInfo:     params.TypeInfo,
			NodeMap:      params.Decorator.Ast.Nodes,
			Importer:     params.Importer,
		})
		defer ctx.Release()

		changed, err = injectNode(ctx, params.Aspects)
		modified = modified || changed

		return err == nil
	}

	dstutil.Apply(params.File, pre, post)
	if err != nil {
		return wovenFile{}, err
	}

	if !modified && !references.HasImportRequests() {
		return wovenFile{}, nil
	}
	if modified {
		span.SetTag("modified", true)
	}
	return wovenFile{
		InjectedFile: InjectedFile{
			References: references,
			Filename:   params.Decorator.Filenames[params.File],
		},
		tree:      params.File,
		decorator: params.Decorator,
		Modified:  modified,
		GoLang:    minGoLang,
	}, nil
}

// injectNode assesses all configured aspects against the current node, and performs any AST
// transformations. It returns whether the AST was indeed modified. In case of an error, the
// injector aborts immediately and returns the error.
func injectNode(ctx context.AdviceContext, aspects []*aspect.Aspect) (mod bool, err error) {
	var orderedAdvice []*advice.OrderedAdvice
	var index int
	for _, inj := range aspects {
		if !inj.JoinPoint.Matches(ctx) {
			continue
		}

		for _, adv := range inj.Advice {
			orderedAdvice = append(orderedAdvice, advice.NewOrderedAdvice(inj.ID, adv, index))
			index++
		}
	}

	if len(orderedAdvice) == 0 {
		return false, nil
	}

	advice.Sort(orderedAdvice)
	for _, act := range orderedAdvice {
		var changed bool
		changed, err := act.Apply(ctx)
		mod = mod || changed
		if err != nil {
			return mod, fmt.Errorf("%q[%d]: %w", act.AspectID, act.Index, err)
		}
	}
	return mod, nil
}
