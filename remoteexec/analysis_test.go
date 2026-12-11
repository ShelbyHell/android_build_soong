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
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/blueprint/pathtools"
)

// The subprocesses exercise the public launcher/worker protocol with different
// execution roots. In particular, worker writes must never modify client inputs.
func TestMain(m *testing.M) {
	var err error
	switch {
	case len(os.Args) > 1 && strings.HasPrefix(os.Args[1], "--test-analysis-client="):
		var invocation struct {
			Client  string
			Request AnalysisRequest
		}
		err = readAnalysisJSON(strings.TrimPrefix(os.Args[1], "--test-analysis-client="), &invocation)
		if err == nil {
			err = RunSoongAnalysis(invocation.Client, invocation.Request)
		}
	case len(os.Args) > 1 && strings.HasPrefix(os.Args[1], "--server_address="):
		err = testAnalysisRewrapper(os.Args[1:])
	case len(os.Args) > 1 && strings.HasPrefix(os.Args[1], "--rbe-analysis-worker="):
		err = RunSoongAnalysisWorker(strings.TrimPrefix(os.Args[1], "--rbe-analysis-worker="), testAnalysisBuilder)
	default:
		os.Exit(m.Run())
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func testAnalysisWrite(root, name string, data []byte, mode os.FileMode) error {
	name = filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		return err
	}
	return os.WriteFile(name, data, mode)
}

func testAnalysisRequest(t *testing.T) AnalysisRequest {
	t.Helper()
	r := AnalysisRequest{
		SourceDir: t.TempDir(), OutDir: "output/build", SoongOutDir: "output/build/soong",
		OutputFile: "output/build/soong/build.ninja", VariablesFile: "output/build/soong/soong.variables",
		AvailableEnvFile: "output/build/soong/soong.environment.available",
		ModuleListFile:   "output/build/.module_paths/Android.bp.list",
	}
	files := map[string]string{
		"source/Android.bp":                       "cc_library { name: \"fixture\" }",
		"source/metadata.json":                    "analysis reads more than Android.bp",
		"source/file with spaces":                 "spaces",
		"source/quote\"and'slash\\name":           "quotes",
		"source/line\nbreak":                      "newline",
		".repo/manifest.xml":                      "not an input",
		".aws/credentials":                        "not an input",
		"source/.git/config":                      "not an input",
		"output/build/target/existing.o":          "unrelated output",
		"output/build/release/flags.json":         "generated prerequisite",
		"output/build/additional/input":           "extra prerequisite",
		"output/build/soong/dexpreopt.config":     "{}",
		"output/build/soong/bin/soong_build":      "placeholder executable",
		r.ModuleListFile:                          "source/Android.bp\n",
		AnalysisClientFile(r.SoongOutDir):         "local transport settings",
		filepath.Join(r.OutDir, ".ninja_log"):     "local execution history",
		filepath.Join(r.SoongOutDir, "old.ninja"): "obsolete output",
	}
	variables, err := json.Marshal(map[string]string{
		"Source": r.SourceDir + "/source", "Root": r.SourceDir,
		"Flags": "output/build/release/flags.json", "OutputDir": r.OutDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	files[r.VariablesFile] = string(variables)
	files[r.AvailableEnvFile] = fmt.Sprintf("{\"entries\":{\"ROOT\":%q}}", r.SourceDir)
	for name, data := range files {
		if err := testAnalysisWrite(r.SourceDir, name, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{
		"Android.bp": "source/Android.bp", "source/link": "metadata.json",
		"source/private-link":  r.SourceDir + "/.aws/credentials",
		"source/external-link": "/missing-analysis-test-target",
	} {
		if err := os.Symlink(target, filepath.Join(r.SourceDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(r.SourceDir, "source/empty"), 0755); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSoongAnalysisInputs(t *testing.T) {
	r := testAnalysisRequest(t)
	inputs, err := collectAnalysisInputs(r, "output/build/soong/bin/soong_build", []string{"output/build/additional/input"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"source/metadata.json", "source/file with spaces", r.VariablesFile,
		r.AvailableEnvFile, r.ModuleListFile, "output/build/soong/bin/soong_build",
		"output/build/release/flags.json", "output/build/additional/input", "output/build/soong/dexpreopt.config"} {
		if !slices.Contains(inputs.Files, name) {
			t.Errorf("missing input %s", name)
		}
	}
	for _, name := range []string{".repo/manifest.xml", ".aws/credentials", "source/.git/config",
		"output/build/target/existing.o", AnalysisClientFile(r.SoongOutDir), "output/build/soong/old.ninja", "source/private-link"} {
		if slices.Contains(inputs.Files, name) {
			t.Errorf("unexpected input %s", name)
		}
	}
	if !slices.Contains(inputs.Directories, "source/empty") {
		t.Error("empty source directory was lost")
	}
	if inputs.Symlinks["source/link"] != "metadata.json" {
		t.Error("source symlink was lost")
	}
	if _, err := collectAnalysisInputs(r, "output/build/soong/bin/soong_build", []string{"missing-input"}); err == nil {
		t.Error("missing explicitly requested input was accepted")
	}
}

func TestSoongAnalysisRelocation(t *testing.T) {
	from, to := "/worker/source", "/client/different-length/source"
	data, err := relocateAnalysisOutput("build.ninja", []byte(from+"/a\nroot = "+from+"\n"+from+"-other/a\n"), from, to)
	if err != nil || string(data) != to+"/a\nroot = "+to+"\n"+from+"-other/a\n" {
		t.Fatalf("text relocation: %q, %v", data, err)
	}
	if _, err := relocateAnalysisOutput("metrics.pb", append([]byte{0, 1}, []byte(from+"/a")...), from, to); err == nil {
		t.Fatal("binary string length would have been corrupted")
	}
	globs := []pathtools.GlobResult{{
		Args:    pathtools.GlobArgs{Pattern: from + "/source/*", Excludes: []string{from + "/source/skip"}},
		Matches: []string{from + "/source/file"}, Deps: []string{from + "/source"},
	}}
	var encoded bytes.Buffer
	if err := pathtools.WriteGlobFile(&encoded, globs); err != nil {
		t.Fatal(err)
	}
	data, err = relocateAnalysisOutput("build.ninja.globs", encoded.Bytes(), from, to)
	if err != nil {
		t.Fatal(err)
	}
	decoder, err := pathtools.NewGlobFileDecoder(bufio.NewReader(bytes.NewReader(data)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := decoder.Decode()
	if err != nil {
		t.Fatal(err)
	}
	want := pathtools.GlobResult{
		Args:    pathtools.GlobArgs{Pattern: to + "/source/*", Excludes: []string{to + "/source/skip"}},
		Matches: []string{to + "/source/file"}, Deps: []string{to + "/source"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("glob round trip: got %#v, want %#v", got, want)
	}
}

func TestSoongAnalysisRoundTrip(t *testing.T) {
	r := testAnalysisRequest(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	builder := filepath.Join(r.SourceDir, "output/build/soong/bin/soong_build")
	if err := os.WriteFile(builder, executable, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(builder, 0755); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(r.SourceDir, "output/build/rewrapper")
	if err := os.WriteFile(wrapper, executable, 0755); err != nil {
		t.Fatal(err)
	}
	sideOutput := filepath.Join(r.SoongOutDir, ".intermediates/generated.h")
	if err := testAnalysisWrite(r.SourceDir, sideOutput, []byte("unchanged header"), 0644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Unix(10, 0)
	if err := os.Chtimes(filepath.Join(r.SourceDir, sideOutput), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	clientFile := filepath.Join(r.SourceDir, AnalysisClientFile(r.SoongOutDir))
	client := AnalysisClient{Rewrapper: wrapper, ServerAddress: "unix:///test-reproxy.sock",
		Platform: "test=success", ExtraInputs: []string{"output/build/additional/input"}}
	invocationFile := filepath.Join(r.SourceDir, "output/build/test-client.json")
	r.Args = []string{"--soong_out=" + filepath.Join(r.SourceDir, r.SoongOutDir), "Android.bp"}
	invocation, err := json.Marshal(struct {
		Client  string
		Request AnalysisRequest
	}{clientFile, r})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(invocationFile, invocation, 0600); err != nil {
		t.Fatal(err)
	}
	variablesBefore, err := os.ReadFile(filepath.Join(r.SourceDir, r.VariablesFile))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for _, fail := range []bool{false, true} {
		if fail {
			client.Platform = "test=failure"
		}
		data, err := json.Marshal(client)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(clientFile, data, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(builder, "--test-analysis-client="+invocationFile)
		cmd.Dir = "/"
		output, err := cmd.CombinedOutput()
		if (err != nil) != fail {
			t.Fatalf("analysis failure=%t: %v\n%s", fail, err, output)
		}
		if fail && !bytes.Contains(output, []byte("remote Soong analysis failed")) {
			t.Fatalf("remote failure was hidden: %s", output)
		}
	}
	for name, want := range map[string]string{
		r.OutputFile:                           "top = " + r.SourceDir + "\n",
		r.OutputFile + ".d":                    r.OutputFile + ": " + r.SourceDir + "/source/Android.bp\n",
		sideOutput:                             "unchanged header",
		"output/build/target/existing.o":       "unrelated output",
		"output/build/.ninja_log":              "local execution history",
		r.VariablesFile:                        string(variablesBefore),
		"output/build/soong/old.ninja":         "obsolete output",
		r.SoongOutDir + "/.intermediates/info": r.SourceDir + "/source/metadata.json",
	} {
		got, err := os.ReadFile(filepath.Join(r.SourceDir, name))
		if err != nil || string(got) != want {
			t.Errorf("restored %s: %q, %v; want %q", name, got, err, want)
		}
	}
	info, err := os.Stat(filepath.Join(r.SourceDir, sideOutput))
	if err != nil || !info.ModTime().Equal(oldTime) {
		t.Fatalf("identical side output changed timestamp: %v, %v", info, err)
	}
	info, err = os.Stat(filepath.Join(r.SourceDir, r.SoongOutDir, ".intermediates/empty"))
	if err != nil || !info.IsDir() {
		t.Fatalf("empty output directory was lost: %v", err)
	}
	target, err := os.Readlink(filepath.Join(r.SourceDir, r.SoongOutDir, ".intermediates/link"))
	if err != nil || target != r.SourceDir+"/source/metadata.json" {
		t.Fatalf("output link was not relocated: %s, %v", target, err)
	}
	globTime, err := os.ReadFile(filepath.Join(r.SourceDir, r.OutputFile+".globs_time"))
	if err != nil {
		t.Fatal(err)
	}
	micros, err := strconv.ParseInt(strings.TrimSpace(string(globTime)), 10, 64)
	if err != nil || micros < start.UnixMicro() || micros > time.Now().UnixMicro() {
		t.Fatalf("glob timestamp is not on the client clock: %q, %v", globTime, err)
	}
	primary, err := os.Stat(filepath.Join(r.SourceDir, r.OutputFile))
	if err != nil {
		t.Fatal(err)
	}
	if primary.ModTime().Before(info.ModTime()) {
		t.Error("primary output was not touched last")
	}
}

func testAnalysisRewrapper(args []string) error {
	flags := make(map[string]string)
	var command []string
	for i, arg := range args {
		if arg == "--" {
			command = args[i+1:]
			break
		}
		key, value, _ := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		flags[key] = value
	}
	for flag, want := range map[string]string{"exec_strategy": "remote", "remote_accept_cache": "false",
		"remote_update_cache": "false", "canonicalize_working_dir": "false",
		"labels": "type=tool,shallow=true"} {
		if flags[flag] != want {
			return fmt.Errorf("unsafe rewrapper setting %s=%s", flag, flags[flag])
		}
	}
	if flags["platform"] == "test=failure" {
		return fmt.Errorf("simulated remote failure")
	}
	root := flags["exec_root"]
	worker, err := os.MkdirTemp("", "soong-analysis-worker-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(worker)
	data, err := os.ReadFile(flags["input_list_paths"])
	if err != nil {
		return err
	}
	for _, name := range strings.Fields(string(data)) {
		if strings.Contains(name, ".repo/") || strings.Contains(name, ".aws/") || strings.HasSuffix(name, "/client.json") {
			return fmt.Errorf("uploaded private client state: %s", name)
		}
		info, err := os.Lstat(filepath.Join(root, name))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("input list contains a directory or symlink: %s", name)
		}
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			return err
		}
		if err := testAnalysisWrite(worker, name, data, info.Mode().Perm()); err != nil {
			return err
		}
	}
	if len(command) < 2 {
		return fmt.Errorf("missing remote builder command")
	}
	for _, arg := range command {
		if strings.Contains(arg, root) {
			return fmt.Errorf("client path in worker arguments: %s", arg)
		}
	}
	cmd := exec.Command(filepath.Join(worker, command[0]), command[1:]...)
	cmd.Dir = worker
	cmd.Env = []string{"PATH=path_disabled"}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	archive := flags["output_files"]
	data, err = os.ReadFile(filepath.Join(worker, archive))
	if err != nil {
		return err
	}
	return testAnalysisWrite(root, archive, data, 0644)
}

func testAnalysisBuilder(root string) error {
	for name, want := range map[string]string{
		"source/file with spaces": "spaces", "source/quote\"and'slash\\name": "quotes",
		"source/line\nbreak": "newline", "source/link": "analysis reads more than Android.bp",
		"output/build/additional/input": "extra prerequisite", "output/build/.ninja_log": "",
	} {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(got) != want {
			return fmt.Errorf("worker input %s: %q, %v", name, got, err)
		}
	}
	for _, name := range []string{".repo", ".aws", "source/.git", "source/private-link", "output/build/target/existing.o",
		"output/build/soong/.rbe-analysis/client.json"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			return fmt.Errorf("unexpected worker input %s: %v", name, err)
		}
	}
	var variables map[string]string
	if err := readAnalysisJSON(filepath.Join(root, "output/build/soong/soong.variables"), &variables); err != nil {
		return err
	}
	if variables["Source"] != root+"/source" || variables["Root"] != root {
		return fmt.Errorf("configuration was not rebased: %#v", variables)
	}
	const ninja = "output/build/soong/build.ninja"
	for name, data := range map[string]string{
		ninja: root + "\n", ninja + ".d": ninja + ": " + root + "/source/Android.bp\n",
		ninja + ".globs_time": "1", "output/build/soong/.intermediates/generated.h": "unchanged header",
		"output/build/soong/.intermediates/info": root + "/source/metadata.json",
	} {
		if name == ninja {
			data = "top = " + root + "\n"
		}
		if err := testAnalysisWrite(root, name, []byte(data), 0644); err != nil {
			return err
		}
	}
	var glob bytes.Buffer
	if err := pathtools.WriteGlobFile(&glob, []pathtools.GlobResult{{Args: pathtools.GlobArgs{Pattern: root + "/source/*"}}}); err != nil {
		return err
	}
	if err := testAnalysisWrite(root, ninja+".globs", glob.Bytes(), 0644); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(root, "output/build/soong/.intermediates/empty"), 0755); err != nil {
		return err
	}
	if err := os.Symlink(root+"/source/metadata.json", filepath.Join(root, "output/build/soong/.intermediates/link")); err != nil {
		return err
	}
	return os.Chdir("/")
}

func TestSoongAnalysisRejectsInvalidArchives(t *testing.T) {
	for _, name := range []string{"../outside", "/absolute", "source/Android.bp", "output/build/soong/.rbe-analysis/client.json", "missing-main", "symlink-parent", "relative-symlink-parent"} {
		t.Run(name, func(t *testing.T) {
			r := testAnalysisRequest(t)
			archive := filepath.Join(r.SourceDir, analysisWorkDir(r.SoongOutDir), "outputs.tar")
			f, err := os.Create(archive)
			if err != nil {
				t.Fatal(err)
			}
			tw := tar.NewWriter(f)
			if name == "symlink-parent" || name == "relative-symlink-parent" {
				target := r.SourceDir + "/source"
				if name == "relative-symlink-parent" {
					target = "soong/.rbe-analysis"
				}
				if err := tw.WriteHeader(&tar.Header{Name: "output/build/escape", Typeflag: tar.TypeSymlink, Linkname: target}); err != nil {
					t.Fatal(err)
				}
				name = "output/build/escape/Android.bp"
			}
			if name == "missing-main" {
				name = "output/build/soong/side-output"
			}
			if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0644, Size: 1}); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(tw, "x"); err != nil {
				t.Fatal(err)
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if err := restoreAnalysisOutputs(r, archive, time.Now()); err == nil {
				t.Fatal("invalid archive was accepted")
			}
			data, err := os.ReadFile(filepath.Join(r.SourceDir, "source/Android.bp"))
			if err != nil || string(data) != "cc_library { name: \"fixture\" }" {
				t.Fatal("archive modified a source file")
			}
		})
	}
}

func TestSoongAnalysisRejectsExistingOutputSymlink(t *testing.T) {
	r := testAnalysisRequest(t)
	if err := testAnalysisWrite(r.SourceDir, r.OutputFile, []byte("local graph"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(r.SourceDir, "source"), filepath.Join(r.SourceDir, r.OutDir, "escape")); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(r.SourceDir, analysisWorkDir(r.SoongOutDir), "outputs.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	for _, name := range []string{r.OutputFile, r.OutputFile + ".d", r.OutputFile + ".globs", r.OutputFile + ".globs_time", filepath.Join(r.OutDir, "escape/Android.bp")} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0644, Size: 1}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := restoreAnalysisOutputs(r, archive, time.Now()); err == nil || !strings.Contains(err.Error(), "without symlinks") {
		t.Fatalf("expected output parent symlink rejection, got %v", err)
	}
	for name, want := range map[string]string{
		r.OutputFile:        "local graph",
		"source/Android.bp": "cc_library { name: \"fixture\" }",
	} {
		data, err := os.ReadFile(filepath.Join(r.SourceDir, name))
		if err != nil || string(data) != want {
			t.Fatalf("local file %s changed after rejected download: %q, %v", name, data, err)
		}
	}
}
