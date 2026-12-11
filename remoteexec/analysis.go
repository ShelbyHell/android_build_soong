// Copyright 2026 The Android Open Source Project
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package remoteexec

import (
	"archive/tar"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/blueprint/pathtools"
)

// AnalysisClient contains only local transport settings. In particular, credentials
// stay in reproxy and this file must not be an input to the remote action.
type AnalysisClient struct {
	Rewrapper     string
	ServerAddress string
	Platform      string
	ExtraInputs   []string
}

type AnalysisRequest struct {
	SourceDir        string
	OutDir           string
	SoongOutDir      string
	OutputFile       string
	VariablesFile    string
	AvailableEnvFile string
	ModuleListFile   string
	Args             []string
}

type analysisManifest struct {
	Request        AnalysisRequest
	Directories    []string
	Symlinks       map[string]string
	InputCopies    map[string]string
	NinjaLogExists bool
}

type analysisInputs struct {
	Files       []string
	Directories []string
	Symlinks    map[string]string
}

func AnalysisClientFile(soongOutDir string) string {
	return filepath.Join(analysisWorkDir(soongOutDir), "client.json")
}

func AnalysisConfigFile(soongOutDir string) string {
	return filepath.Join(analysisWorkDir(soongOutDir), "analysis.json")
}

func analysisWorkDir(soongOutDir string) string {
	return filepath.Join(soongOutDir, ".rbe-analysis")
}

func pathUnder(dir, name string) bool {
	rel, err := filepath.Rel(dir, name)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

func analysisRelativePath(root, name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("missing RBE analysis path")
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(root, name)
	}
	rel, err := filepath.Rel(root, name)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("RBE analysis requires paths inside the source tree: %q", name)
	}
	return rel, nil
}

// RunSoongAnalysis runs the primary builder through the existing reproxy. The
// action returns an archive of analysis outputs rather than an output directory:
// downloading all of OUT_DIR would also overwrite unrelated build artifacts.
func RunSoongAnalysis(clientFile string, request AnalysisRequest) error {
	start := time.Now()
	var client AnalysisClient
	if err := readAnalysisJSON(clientFile, &client); err != nil {
		return err
	}
	if client.Rewrapper == "" || client.ServerAddress == "" {
		return fmt.Errorf("RBE analysis requires a rewrapper and a running reproxy")
	}
	root, err := filepath.Abs(request.SourceDir)
	if err != nil {
		return err
	}
	request.SourceDir = root
	for _, name := range []*string{&request.OutDir, &request.SoongOutDir, &request.OutputFile,
		&request.VariablesFile, &request.AvailableEnvFile, &request.ModuleListFile} {
		*name, err = analysisRelativePath(root, *name)
		if err != nil {
			return err
		}
	}
	if !pathUnder(request.OutDir, request.SoongOutDir) || !pathUnder(request.SoongOutDir, request.OutputFile) {
		return fmt.Errorf("RBE analysis requires Soong outputs inside OUT_DIR")
	}
	// An output symlink could alias a source directory or escape the execution root.
	resolvedOut, err := filepath.EvalSymlinks(filepath.Join(root, request.OutDir))
	if err != nil {
		return err
	}
	if resolvedOut != filepath.Join(root, request.OutDir) {
		return fmt.Errorf("RBE analysis does not support a symlinked OUT_DIR")
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	binary, err = analysisRelativePath(root, binary)
	if err != nil {
		return err
	}
	inputs, err := collectAnalysisInputs(request, binary, client.ExtraInputs)
	if err != nil {
		return err
	}
	workDir := analysisWorkDir(request.SoongOutDir)
	if err := os.MkdirAll(filepath.Join(root, workDir), 0755); err != nil {
		return err
	}
	manifestFile := filepath.Join(workDir, "request.json")
	_, err = os.Stat(filepath.Join(root, request.OutDir, ".ninja_log"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	manifest := analysisManifest{Request: request, Directories: inputs.Directories,
		Symlinks: inputs.Symlinks, NinjaLogExists: err == nil}
	inputDir, err := os.MkdirTemp(filepath.Join(root, workDir), "inputs-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(inputDir)
	files, err := stageAnalysisInputs(root, inputDir, inputs.Files, &manifest)
	if err != nil {
		return err
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, manifestFile), data, 0644); err != nil {
		return err
	}
	files = append(files, manifestFile)
	slices.Sort(files)
	files = slices.Compact(files)
	var rsp strings.Builder
	for _, name := range files {
		rsp.WriteString(name)
		rsp.WriteByte('\n')
	}
	inputList := filepath.Join(root, workDir, "inputs.rsp")
	if err := os.WriteFile(inputList, []byte(rsp.String()), 0644); err != nil {
		return err
	}
	archive := filepath.Join(workDir, "outputs.tar")
	if err := os.Remove(filepath.Join(root, archive)); err != nil && !os.IsNotExist(err) {
		return err
	}
	args := []string{
		"--server_address=" + client.ServerAddress,
		"--exec_root=" + root,
		"--exec_strategy=remote",
		"--labels=type=tool,tool=soong_analysis,shallow=true",
		"--input_list_paths=" + inputList,
		"--canonicalize_working_dir=false",
		"--env_var_allowlist=PATH",
		"--output_files=" + archive,
		"--download_outputs=true",
		// Analysis also produces timestamps and local state. Until these have a
		// cache-independent contract, use CAS for inputs without caching the action.
		"--remote_accept_cache=false",
		"--remote_update_cache=false",
	}
	if client.Platform != "" {
		args = append(args, "--platform="+client.Platform)
	}
	args = append(args, "--", binary, "--rbe-analysis-worker="+manifestFile)
	for _, arg := range request.Args {
		if flag, value, ok := strings.Cut(arg, "="); ok {
			arg = flag + "=" + strings.TrimPrefix(value, root+string(filepath.Separator))
		} else {
			arg = strings.TrimPrefix(arg, root+string(filepath.Separator))
		}
		args = append(args, arg)
	}
	wrapper := client.Rewrapper
	if !filepath.IsAbs(wrapper) {
		wrapper = filepath.Join(root, wrapper)
	}
	cmd := exec.Command(wrapper, args...)
	cmd.Dir = root
	cmd.Env = []string{"PATH=path_disabled"}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("remote Soong analysis failed: %w", err)
	}
	return restoreAnalysisOutputs(request, filepath.Join(root, archive), start)
}

func readAnalysisJSON(name string, value interface{}) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

// reclient's input-list parser splits on whitespace and strips quotes rather
// than implementing shell escaping. Stage names it cannot represent under safe
// aliases, then put them back before analysis. Symlinks are carried in the
// manifest as well, so reclient never follows links into checkout metadata or
// files outside the source tree.
func stageAnalysisInputs(root, stage string, inputs []string, manifest *analysisManifest) ([]string, error) {
	manifest.InputCopies = make(map[string]string)
	files := make([]string, 0, len(inputs))
	for _, name := range inputs {
		if strings.IndexFunc(name, unicode.IsSpace) < 0 && !strings.ContainsAny(name, "\"'\\") {
			files = append(files, name)
			continue
		}
		alias := filepath.Join(stage, fmt.Sprintf("%x", sha256.Sum256([]byte(name))))
		if err := os.Link(filepath.Join(root, name), alias); err != nil {
			// OUT_DIR may be a mount point on another filesystem.
			if err := copyAnalysisInput(filepath.Join(root, name), alias); err != nil {
				return nil, fmt.Errorf("stage RBE analysis input %s: %w", name, err)
			}
		}
		rel, err := filepath.Rel(root, alias)
		if err != nil {
			return nil, err
		}
		manifest.InputCopies[rel] = name
		files = append(files, rel)
	}
	return files, nil
}

func copyAnalysisInput(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	closeErr := out.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// collectAnalysisInputs includes source contents, not just Android.bp files:
// plugins can read metadata and globs must see the same source namespace.
func collectAnalysisInputs(r AnalysisRequest, binary string, extra []string) (analysisInputs, error) {
	inputs := analysisInputs{Symlinks: make(map[string]string)}
	add := func(name string, source bool) error {
		rel, err := analysisRelativePath(r.SourceDir, name)
		if err != nil {
			return err
		}
		return filepath.WalkDir(filepath.Join(r.SourceDir, rel), func(name string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(r.SourceDir, name)
			if err != nil {
				return err
			}
			if pathUnder(analysisWorkDir(r.SoongOutDir), rel) || (source && pathUnder(r.OutDir, rel)) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Name() == ".git" || d.Name() == ".repo" {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				target, err := os.Readlink(name)
				if err != nil {
					return err
				}
				inputs.Symlinks[rel] = target
			}
			if d.IsDir() {
				// Model directories separately so a directory whose only child
				// is .git does not recursively upload repository metadata.
				inputs.Directories = append(inputs.Directories, rel)
			} else if d.Type().IsRegular() {
				inputs.Files = append(inputs.Files, rel)
			} else if d.Type()&os.ModeSymlink != 0 {
				return nil
			} else {
				return fmt.Errorf("unsupported RBE analysis input: %s", rel)
			}
			return nil
		})
	}
	entries, err := os.ReadDir(r.SourceDir)
	if err != nil {
		return inputs, err
	}
	for _, entry := range entries {
		// Checkout metadata and user configuration are not source inputs.
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if err := add(entry.Name(), true); err != nil {
			return inputs, err
		}
	}
	for _, name := range []string{binary, r.VariablesFile, r.AvailableEnvFile, filepath.Dir(r.ModuleListFile)} {
		if err := add(name, false); err != nil {
			return inputs, err
		}
	}
	// Product configuration can create analysis inputs under OUT_DIR, such as
	// dexpreopt.config and release flag files. Follow existing paths in its JSON.
	var variables interface{}
	if err := readAnalysisJSON(filepath.Join(r.SourceDir, r.VariablesFile), &variables); err != nil {
		return inputs, err
	}
	var configPaths func(interface{}) error
	configPaths = func(value interface{}) error {
		switch value := value.(type) {
		case map[string]interface{}:
			for _, child := range value {
				if err := configPaths(child); err != nil {
					return err
				}
			}
		case []interface{}:
			for _, child := range value {
				if err := configPaths(child); err != nil {
					return err
				}
			}
		case string:
			rel, err := analysisRelativePath(r.SourceDir, value)
			if err == nil && pathUnder(r.OutDir, rel) {
				if info, err := os.Stat(filepath.Join(r.SourceDir, rel)); err == nil {
					// Directory-valued product variables are commonly output
					// destinations, not analysis prerequisites. Do not upload
					// unrelated build artifacts through one of those values.
					if !info.IsDir() {
						return add(rel, false)
					}
				} else if !os.IsNotExist(err) {
					return err
				}
			}
		}
		return nil
	}
	if err := configPaths(variables); err != nil {
		return inputs, err
	}
	optional := []string{filepath.Join(r.SoongOutDir, "dexpreopt.config"), filepath.Join(r.SoongOutDir, "soong.extra.variables")}
	for _, name := range append(optional, extra...) {
		rel, err := analysisRelativePath(r.SourceDir, name)
		if err != nil {
			return inputs, err
		}
		if _, err := os.Stat(filepath.Join(r.SourceDir, rel)); os.IsNotExist(err) && slices.Contains(optional, name) {
			continue
		}
		if err := add(rel, false); err != nil {
			return inputs, err
		}
	}
	slices.Sort(inputs.Files)
	inputs.Files = slices.Compact(inputs.Files)
	slices.Sort(inputs.Directories)
	inputs.Directories = slices.Compact(inputs.Directories)
	return inputs, nil
}

// RunSoongAnalysisWorker executes analysis in the worker's source directory and
// packages every changed output, including files written during graph evaluation.
func RunSoongAnalysisWorker(manifestFile string, run func(string) error) error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	var manifest analysisManifest
	if err := readAnalysisJSON(manifestFile, &manifest); err != nil {
		return err
	}
	r := manifest.Request
	for _, dir := range manifest.Directories {
		if !filepath.IsLocal(dir) {
			return fmt.Errorf("invalid analysis input directory %q", dir)
		}
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			return err
		}
	}
	for alias, name := range manifest.InputCopies {
		if !filepath.IsLocal(alias) || !filepath.IsLocal(name) {
			return fmt.Errorf("invalid staged analysis input %q", name)
		}
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(name)), 0755); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(root, alias), filepath.Join(root, name)); err != nil {
			return err
		}
	}
	for name, target := range manifest.Symlinks {
		if !filepath.IsLocal(name) {
			return fmt.Errorf("invalid analysis input symlink %q", name)
		}
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(name)), 0755); err != nil {
			return err
		}
		if err := os.Symlink(relocateAnalysisPath(target, r.SourceDir, root), filepath.Join(root, name)); err != nil {
			return err
		}
	}
	workDir := filepath.Join(root, analysisWorkDir(r.SoongOutDir))
	if err := os.MkdirAll(workDir, 0755); err != nil {
		return err
	}
	// The environment and product variables may contain absolute source paths.
	// Rebase textual setup inputs on the worker, but never return those copies.
	err = filepath.WalkDir(filepath.Join(root, r.OutDir), func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if pathUnder(workDir, name) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			// Avoid loading the builder or other large toolchain inputs as text.
			switch filepath.Ext(name) {
			case ".json", ".variables", ".config", ".list", ".available":
				data, err := os.ReadFile(name)
				if err != nil {
					return err
				}
				rebased, err := relocateAnalysisOutput(name, data, r.SourceDir, root)
				if err != nil {
					return err
				}
				if !bytes.Equal(data, rebased) {
					return os.WriteFile(name, rebased, 0644)
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if manifest.NinjaLogExists {
		if err := os.WriteFile(filepath.Join(root, r.OutDir, ".ninja_log"), nil, 0644); err != nil {
			return err
		}
	}
	before, err := analysisOutputState(root, r.OutDir, workDir)
	if err != nil {
		return err
	}
	if err := run(root); err != nil {
		return err
	}
	// soong_build normally runs from / to catch accidental relative I/O.
	if err := os.Chdir(root); err != nil {
		return err
	}
	after, err := analysisOutputState(root, r.OutDir, workDir)
	if err != nil {
		return err
	}
	archive, err := os.Create(filepath.Join(workDir, "outputs.tar"))
	if err != nil {
		return err
	}
	tw := tar.NewWriter(archive)
	names := make([]string, 0, len(after))
	for name, state := range after {
		if previous, ok := before[name]; !ok || previous != state {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		if err := archiveAnalysisOutput(tw, root, r.SourceDir, name); err != nil {
			tw.Close()
			archive.Close()
			return err
		}
	}
	if err := tw.Close(); err != nil {
		archive.Close()
		return err
	}
	return archive.Close()
}

type analysisFileState struct {
	Mode os.FileMode
	Hash [sha256.Size]byte
}

func analysisOutputState(root, outDir, exclude string) (map[string]analysisFileState, error) {
	state := make(map[string]analysisFileState)
	err := filepath.WalkDir(filepath.Join(root, outDir), func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if pathUnder(exclude, name) {
			return filepath.SkipDir
		}
		var hash [sha256.Size]byte
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(name)
			if err != nil {
				return err
			}
			hash = sha256.Sum256([]byte(target))
		} else if d.Type().IsRegular() {
			hash, err = analysisFileHash(name)
			if err != nil {
				return err
			}
		} else if !d.IsDir() {
			return fmt.Errorf("unsupported analysis output: %s", name)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		state[rel] = analysisFileState{Mode: info.Mode(), Hash: hash}
		return nil
	})
	return state, err
}

func analysisFileHash(name string) ([sha256.Size]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return analysisHashFile(f)
}

func analysisHashFile(f *os.File) ([sha256.Size]byte, error) {
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return [sha256.Size]byte{}, err
	}
	return [sha256.Size]byte(h.Sum(nil)), nil
}

func archiveAnalysisOutput(tw *tar.Writer, root, clientRoot, name string) error {
	info, err := os.Lstat(filepath.Join(root, name))
	if err != nil {
		return err
	}
	target := ""
	var data []byte
	if info.Mode()&os.ModeSymlink != 0 {
		target, err = os.Readlink(filepath.Join(root, name))
		target = relocateAnalysisPath(target, root, clientRoot)
	} else if info.Mode().IsRegular() {
		data, err = os.ReadFile(filepath.Join(root, name))
		if err == nil {
			data, err = relocateAnalysisOutput(name, data, root, clientRoot)
		}
	}
	if err != nil {
		return err
	}
	header, err := tar.FileInfoHeader(info, target)
	if err != nil {
		return err
	}
	header.Name = filepath.ToSlash(name)
	if info.Mode().IsRegular() {
		header.Size = int64(len(data))
	}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	if len(data) > 0 {
		_, err = tw.Write(data)
	}
	return err
}

func relocateAnalysisOutput(name string, data []byte, from, to string) ([]byte, error) {
	if !bytes.Contains(data, []byte(from)) {
		return data, nil
	}
	if strings.HasSuffix(name, ".globs") {
		decoder, err := pathtools.NewGlobFileDecoder(bufio.NewReader(bytes.NewReader(data)))
		if err != nil {
			return nil, err
		}
		iter, iterErr := decoder.Iter()
		var globs []pathtools.GlobResult
		replace := func(s string) string { return relocateAnalysisPath(s, from, to) }
		for glob := range iter {
			glob.Args.Pattern = replace(glob.Args.Pattern)
			for _, list := range [][]string{glob.Args.Excludes, glob.Matches, glob.Deps} {
				for i := range list {
					list[i] = replace(list[i])
				}
			}
			globs = append(globs, glob)
		}
		if err := iterErr(); err != nil {
			return nil, err
		}
		var out bytes.Buffer
		if err := pathtools.WriteGlobFile(&out, globs); err != nil {
			return nil, err
		}
		return out.Bytes(), nil
	}
	// Replacing bytes inside a protobuf or another binary format would corrupt
	// its string lengths. Fail rather than return an unusable build graph.
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, fmt.Errorf("cannot relocate worker paths in binary analysis output %s", name)
	}
	for _, b := range data {
		if b < 32 && b != '\n' && b != '\r' && b != '\t' {
			return nil, fmt.Errorf("cannot relocate worker paths in binary analysis output %s", name)
		}
	}
	return relocateAnalysisText(data, from, to), nil
}

func relocateAnalysisText(data []byte, from, to string) []byte {
	var out bytes.Buffer
	remaining := data
	for {
		i := bytes.Index(remaining, []byte(from))
		if i < 0 {
			out.Write(remaining)
			return out.Bytes()
		}
		end := i + len(from)
		out.Write(remaining[:i])
		// Do not rewrite a different path that happens to share the prefix.
		if end == len(remaining) || strings.ContainsRune("/\"' \t\n\r:;)", rune(remaining[end])) {
			out.WriteString(to)
		} else {
			out.WriteString(from)
		}
		remaining = remaining[end:]
	}
}

func relocateAnalysisPath(name, from, to string) string {
	if name == from {
		return to
	}
	if strings.HasPrefix(name, from+string(filepath.Separator)) {
		return to + strings.TrimPrefix(name, from)
	}
	return name
}

func analysisOutputParents(root *os.Root, name string) error {
	for dir := filepath.Dir(name); dir != "."; dir = filepath.Dir(dir) {
		info, err := root.Lstat(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("analysis output parent must be a directory without symlinks: %s", dir)
		}
	}
	return nil
}

func restoreAnalysisOutputs(r AnalysisRequest, archiveFile string, start time.Time) error {
	f, err := os.Open(archiveFile)
	if err != nil {
		return fmt.Errorf("missing remote analysis outputs: %w", err)
	}
	defer f.Close()
	stage, err := os.MkdirTemp(filepath.Dir(archiveFile), "download-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	staged, err := os.OpenRoot(stage)
	if err != nil {
		return err
	}
	defer staged.Close()
	tr := tar.NewReader(f)
	var names []string
	seen := make(map[string]bool)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.FromSlash(header.Name)
		name = filepath.Clean(name)
		if !filepath.IsLocal(name) || !pathUnder(r.OutDir, name) || pathUnder(analysisWorkDir(r.SoongOutDir), name) || seen[name] {
			return fmt.Errorf("invalid remote analysis output %q", header.Name)
		}
		if err := analysisOutputParents(staged, name); err != nil {
			return err
		}
		if err := staged.MkdirAll(filepath.Dir(name), 0755); err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := staged.MkdirAll(name, os.FileMode(header.Mode)&0777); err != nil {
				return err
			}
		case tar.TypeReg:
			out, err := staged.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, os.FileMode(header.Mode)&0777)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, tr)
			closeErr := out.Close()
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
		case tar.TypeSymlink:
			target := header.Linkname
			if !filepath.IsAbs(target) {
				target = filepath.Join(r.SourceDir, filepath.Dir(name), target)
			}
			if !pathUnder(r.SourceDir, target) {
				return fmt.Errorf("remote analysis symlink escapes source tree: %s", name)
			}
			if err := staged.Symlink(header.Linkname, name); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported remote analysis archive entry %s", name)
		}
		seen[name] = true
		names = append(names, name)
	}
	for _, name := range []string{r.OutputFile, r.OutputFile + ".d", r.OutputFile + ".globs", r.OutputFile + ".globs_time"} {
		if !seen[name] {
			return fmt.Errorf("remote analysis did not produce %s", name)
		}
		info, err := staged.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("remote analysis requires a regular output file: %s", name)
		}
	}
	root, err := os.OpenRoot(filepath.Join(r.SourceDir, r.OutDir))
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range names {
		rel, err := filepath.Rel(r.OutDir, name)
		if err != nil {
			return err
		}
		if err := analysisOutputParents(root, rel); err != nil {
			return err
		}
	}
	// Install the main output only after every side output is in place.
	names = slices.DeleteFunc(names, func(name string) bool { return name == r.OutputFile })
	names = append(names, r.OutputFile)
	for _, name := range names {
		rel, err := filepath.Rel(r.OutDir, name)
		if err != nil {
			return err
		}
		if err := root.MkdirAll(filepath.Dir(rel), 0755); err != nil {
			return err
		}
		// Keep timestamps for identical side outputs, as local WriteFileIfChanged
		// does, so downloading analysis does not force unrelated compilation.
		info, err := staged.Lstat(name)
		if err != nil {
			return err
		}
		if info.IsDir() {
			if err := root.MkdirAll(rel, info.Mode().Perm()); err != nil {
				return err
			}
			continue
		}
		if old, err := root.Lstat(rel); err == nil && info.Mode().IsRegular() && old.Mode() == info.Mode() && old.Size() == info.Size() {
			a, errA := analysisFileHash(filepath.Join(stage, name))
			if oldFile, err := root.Open(rel); err == nil {
				b, errB := analysisHashFile(oldFile)
				if errA == nil && errB == nil && a == b {
					continue
				}
			}
		}
		stageRel, err := filepath.Rel(filepath.Join(r.SourceDir, r.OutDir), filepath.Join(stage, name))
		if err != nil {
			return err
		}
		if err := root.Rename(stageRel, rel); err != nil {
			return err
		}
	}
	// Use the client's clock for future glob checks. Touch the primary output
	// last so dependencies generated by analysis do not immediately invalidate it.
	outputRel, err := filepath.Rel(r.OutDir, r.OutputFile)
	if err != nil {
		return err
	}
	if err := root.WriteFile(outputRel+".globs_time", []byte(fmt.Sprintf("%d\n", start.UnixMicro())), 0644); err != nil {
		return err
	}
	now := time.Now()
	return root.Chtimes(outputRel, now, now)
}
