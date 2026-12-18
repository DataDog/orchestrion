// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package proxy

import (
	"bytes"
	gocontext "context"
	"errors"
	"fmt"
	"go/version"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/DataDog/orchestrion/internal/files"
	"github.com/DataDog/orchestrion/internal/injector/aspect/context"
	"github.com/DataDog/orchestrion/internal/jobserver/client"
	"github.com/DataDog/orchestrion/internal/jobserver/nbt"
	"github.com/DataDog/orchestrion/internal/jobserver/pkgs"
	"github.com/DataDog/orchestrion/internal/toolexec/aspect/linkdeps"
	"github.com/DataDog/orchestrion/internal/toolexec/importcfg"
	"github.com/anchore/ar"
	"github.com/rs/zerolog"
)

//go:generate go run github.com/DataDog/orchestrion/internal/toolexec/proxy/generator -command=compile

type compileFlagSet struct {
	Asmhdr      string `ddflag:"-asmhdr"`
	BuildID     string `ddflag:"-buildid"`
	ImportCfg   string `ddflag:"-importcfg"`
	Lang        string `ddflag:"-lang"`
	LinkObj     string `ddflag:"-linkobj"`
	Output      string `ddflag:"-o"`
	Package     string `ddflag:"-p"`
	ShowVersion bool   `ddflag:"-V"`
}

// CompileCommand represents a go tool `compile` invocation
type CompileCommand struct {
	command
	Files []string
	Flags compileFlagSet
	// WorkDir is the $WORK directory managed by the go toolchain.
	WorkDir string

	// LinkDeps lists all link-time dependencies that must be honored to link a
	// dependent of the built package. If not blank, this is written to disk, then
	// appended to the archive output.
	LinkDeps linkdeps.LinkDeps

	// importPath is the import path of the package being built.
	importPath string
	// testMain records whether the original compiler inputs identify Go's generated test main.
	testMain bool
	// testVariantFor is set when this command produces Go's generated test-main archive.
	testVariantFor string
	// testMainPackageFiles records reverse test variants selected before the
	// generated test main is compiled so the linker can replay the same closure.
	testMainPackageFiles map[string]string
	// testMainReverseRoots identifies the package roots needed to reconstruct the
	// reverse closure if cached metadata outlives one of its referenced archives.
	testMainReverseRoots map[string]struct{}
	// finishToken is the token returned by the job server in response to the
	// [nbt.StartRequest] when the operation needs to continue, and that is then
	// forwarded to the [nbt.FinishRequest].
	finishToken string
}

func (*CompileCommand) Type() CommandType { return CommandTypeCompile }

// ToolchainVersion returns the Go version of the invoked compiler, not the language version
// selected by -lang or the toolchain that built Orchestrion.
func (c *CompileCommand) ToolchainVersion(ctx gocontext.Context) (string, error) {
	var stdout strings.Builder
	cmd := NewCommand([]string{c.args[0], "-V=full"})
	if err := RunCommand(ctx, &cmd, func(cmd *exec.Cmd) { cmd.Stdout = &stdout }); err != nil {
		return "", fmt.Errorf("querying compiler version: %w", err)
	}
	fields := strings.Fields(stdout.String())
	for _, field := range fields {
		if version.IsValid(field) {
			return field, nil
		}
	}
	if slices.Contains(fields, "devel") {
		return "devel", nil
	}
	return "", fmt.Errorf("compiler %q returned no Go version: %q", c.args[0], stdout.String())
}

func (c *CompileCommand) ShowVersion() bool {
	return c.Flags.ShowVersion
}

// TestMain returns true if the compiled package name is "main" and its original
// compiler inputs include Go's generated test-main source, which is named
// `_testmain.go`, or `_testmain.cover.go` in coverage-enabled builds. Callers
// should also validate that the declared package import path ends in `.test`.
func (c *CompileCommand) TestMain() bool {
	return c.testMain
}

// testMainFileNames are the base names Go may use for the generated test-main
// source file. Coverage-enabled builds run the generated file through
// `go tool cover`, which renames it by replacing the `.go` suffix with
// `.cover.go`.
var testMainFileNames = []string{"_testmain.go", "_testmain.cover.go"}

func (c *CompileCommand) detectTestMain() bool {
	if c.Flags.Package != "main" {
		return false
	}

	for _, f := range c.GoFiles() {
		if slices.Contains(testMainFileNames, filepath.Base(f)) {
			return true
		}
	}
	return false
}

func (cmd *CompileCommand) SetLang(to context.GoLangVersion) error {
	if to.IsAny() {
		return nil
	}

	if cmd.Flags.Lang == "" {
		return nil
	}

	if curr, _ := context.ParseGoLangVersion(cmd.Flags.Lang); context.Compare(curr, to) >= 0 {
		return nil
	}

	if err := cmd.SetFlag("-lang", to.String()); err != nil {
		return err
	}
	cmd.Flags.Lang = to.String()
	return nil
}

// ObjDir returns the per-package build directory for this compile command.
// When -importcfg is set, its parent directory is always the package's unique
// $WORK/bNNN directory. On Go 1.28 and newer, -o points into a shared
// $WORK/export directory, so generated files must be placed under ObjDir.
func (c *CompileCommand) ObjDir() string {
	if c.Flags.ImportCfg != "" {
		return filepath.Dir(c.Flags.ImportCfg)
	}
	return filepath.Dir(c.Flags.Output)
}

// GoFiles returns the list of Go files passed as arguments to cmd
func (cmd *CompileCommand) GoFiles() []string {
	files := make([]string, 0, len(cmd.Files))
	for _, path := range cmd.Files {
		if !strings.HasSuffix(path, ".go") {
			continue
		}
		files = append(files, path)
	}

	return files
}

// AddFiles adds the provided go files paths to the list of Go files passed
// as arguments to cmd
func (cmd *CompileCommand) AddFiles(files []string) {
	paramIdx := len(cmd.args)
	cmd.args = append(cmd.args, files...)
	cmd.Files = append(cmd.Files, files...)
	for i, f := range files {
		cmd.paramPos[f] = paramIdx + i
	}
}

func (cmd *CompileCommand) Close(ctx gocontext.Context, cmdErr error) (err error) {
	defer func() { err = errors.Join(err, cmd.command.Close(ctx, cmdErr)) }()

	if cmdErr == nil {
		// Success so far, attach metadata before notifying the artifact cache.
		err = cmd.attachLinkDeps(ctx)
		if err == nil {
			err = cmd.attachTestMain()
		}
	}

	err = errors.Join(err, cmd.notifyJobServer(ctx, errors.Join(cmdErr, err)))

	return err
}

func (cmd *CompileCommand) attachLinkDeps(ctx gocontext.Context) (err error) {
	if cmd.LinkDeps.Empty() {
		return nil
	}

	if _, err := os.Stat(cmd.Flags.Output); errors.Is(err, os.ErrNotExist) {
		// Already failing, not doing anything...
		return nil
	} else if err != nil {
		return err
	}

	orchestrionDir := filepath.Join(cmd.ObjDir(), "orchestrion")
	if err := os.MkdirAll(orchestrionDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %q: %w", orchestrionDir, err)
	}

	var buf bytes.Buffer
	if err := cmd.LinkDeps.Write(&buf); err != nil {
		return fmt.Errorf("writing "+linkdeps.Filename+": %w", err)
	}

	log := zerolog.Ctx(ctx)
	log.Trace().Str("archive", cmd.Flags.Output).Array(linkdeps.Filename, &cmd.LinkDeps).Msg("Adding " + linkdeps.Filename + " file in archive")

	file, err := os.OpenFile(cmd.Flags.Output, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("opening archive: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()

	wr := ar.NewWriter(file)
	if err := wr.WriteHeader(&ar.Header{Name: linkdeps.Filename, Mode: 0o644, Size: int64(buf.Len())}); err != nil {
		return fmt.Errorf("writing header: %w", err)
	}
	if _, err := wr.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("writing "+linkdeps.Filename+" entry: %w", err)
	}

	return nil
}

func (cmd *CompileCommand) notifyJobServer(ctx gocontext.Context, cmdErr error) error {
	if cmd.finishToken == "" {
		zerolog.Ctx(ctx).Info().Msg("No finish token, skipping job server notification...")
		return nil
	}

	jobs, err := client.FromEnvironment(ctx, cmd.WorkDir)
	if err != nil {
		return err
	}

	var (
		errorMessage *string
		files        map[nbt.Label]string
	)
	if cmdErr != nil {
		msg := cmdErr.Error()
		errorMessage = &msg
	} else {
		files = make(map[nbt.Label]string, 3)
		if filename := cmd.Flags.Output; filename != "" {
			files[nbt.LabelArchive] = filename
		}
		if filename := cmd.Flags.LinkObj; filename != "" {
			files[nbt.LabelLinkObj] = filename
		}
		if filename := cmd.Flags.Asmhdr; filename != "" {
			files[nbt.LabelAsmhdr] = filename
		}
	}

	_, err = client.Request(ctx, jobs, nbt.FinishRequest{
		ImportPath:  cmd.importPath,
		BuildID:     cmd.Flags.BuildID,
		FinishToken: cmd.finishToken,
		Files:       files,
		Error:       errorMessage,
	})

	return err
}

// parseCompileCommand parses a [*CompileCommand] from the provided arguments.
// It sends an [nbt.StartRequest] to the job server to determine whether a
// previous execution of the same command has produced re-usable artifacts;
// in which case it copies them into place and returns nil.
func parseCompileCommand(ctx gocontext.Context, importPath string, args []string) (*CompileCommand, error) {
	if len(args) == 0 {
		return nil, errors.New("unexpected number of command arguments")
	}
	cmd := &CompileCommand{command: NewCommand(args), importPath: importPath}
	pos, err := cmd.Flags.parse(args[1:])
	if err != nil {
		return nil, err
	}
	cmd.Files = pos
	cmd.testMain = cmd.detectTestMain()

	if cmd.Flags.ImportCfg == "" {
		return cmd, nil
	}

	// The WorkDir is the parent of the stage directory, which is where the importcfg file is located.
	cmd.WorkDir = filepath.Dir(filepath.Dir(cmd.Flags.ImportCfg))

	jobs, err := client.FromEnvironment(ctx, cmd.WorkDir)
	if err != nil {
		return nil, err
	}

	res, err := client.Request(ctx, jobs, nbt.StartRequest{
		ImportPath:       importPath,
		BuildID:          cmd.Flags.BuildID,
		ParentImportPath: pkgs.ResolveParentImportPath(),
	})
	if err != nil {
		return nil, fmt.Errorf("sending never-build-twice request: %w", err)
	}

	if res.FinishToken != "" {
		cmd.finishToken = res.FinishToken

		imports, err := importcfg.ParseFile(ctx, cmd.Flags.ImportCfg)
		if err != nil {
			return nil, fmt.Errorf("parsing %q: %w", cmd.Flags.ImportCfg, err)
		}

		cmd.LinkDeps, err = linkdeps.FromImportConfig(ctx, &imports)
		if err != nil {
			return nil, fmt.Errorf("reading %s closure from %s: %w", linkdeps.Filename, cmd.Flags.ImportCfg, err)
		}

		return cmd, nil
	}

	if outputFile := cmd.Flags.Output; outputFile != "" {
		filename := res.Files[nbt.LabelArchive]
		if filename == "" {
			return nil, fmt.Errorf("missing %q object in re-usable artifacts", nbt.LabelArchive)
		}
		if err := files.Copy(ctx, filename, outputFile); err != nil {
			return nil, fmt.Errorf("re-using %q object: %w", nbt.LabelArchive, err)
		}
		// We place a "reused" marker next to the output file to identify that it was re-used.
		if err := os.WriteFile(filename+".reused", nil, 0o644); err != nil {
			return nil, fmt.Errorf("creating re-used marker for %s: %w", filename, err)
		}
	}

	if outputFile := cmd.Flags.LinkObj; outputFile != "" {
		filename := res.Files[nbt.LabelLinkObj]
		if filename == "" {
			return nil, fmt.Errorf("missing %q object in re-usable artifacts", nbt.LabelLinkObj)
		}
		if err := files.Copy(ctx, filename, outputFile); err != nil {
			return nil, fmt.Errorf("re-using %q object: %w", nbt.LabelLinkObj, err)
		}
		// We place a "reused" marker next to the output file to identify that it was re-used.
		if err := os.WriteFile(filename+".reused", nil, 0o644); err != nil {
			return nil, fmt.Errorf("creating re-used marker for %s: %w", filename, err)
		}
	}

	if outputFile := cmd.Flags.Asmhdr; outputFile != "" {
		filename := res.Files[nbt.LabelAsmhdr]
		if filename == "" {
			return nil, fmt.Errorf("missing %q object in re-usable artifacts", nbt.LabelAsmhdr)
		}
		if err := files.Copy(ctx, filename, outputFile); err != nil {
			return nil, fmt.Errorf("re-using %q object: %w", nbt.LabelAsmhdr, err)
		}
		// We place a "reused" marker next to the output file to identify that it was re-used.
		if err := os.WriteFile(filename+".reused", nil, 0o644); err != nil {
			return nil, fmt.Errorf("creating re-used marker for %s: %w", filename, err)
		}
	}

	zerolog.Ctx(ctx).Info().Msg("Re-used previously built artifacts from compile command. Returning a nil *CompileCommand.")
	return nil, nil
}

var _ Command = (*CompileCommand)(nil)
