// Copyright 2020 Google Inc. All rights reserved.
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

package build

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"android/soong/remoteexec"
)

func TestReproxyMetrics(t *testing.T) {
	// RBE is only supported on linux.
	if runtime.GOOS != "linux" {
		t.Skip("RBE is only supported on linux")
	}
	ctx := testContext()
	tests := []struct {
		description string
		env         []string
		generated   bool
	}{{
		description: "RBE disabled",
		env: []string{
			"NOSTART_RBE=true",
		},
	}, {
		description: "rbe metrics generated",
		env: []string{
			"USE_RBE=true",
		},
		generated: true,
	}}

	for _, tt := range tests {
		t.Run(tt.description, func(t *testing.T) {
			tmpDir := t.TempDir()

			rbeBootstrapCmd := filepath.Join(tmpDir, bootstrapCmd)
			if err := os.WriteFile(rbeBootstrapCmd, []byte(rbeBootstrapProgram), 0755); err != nil {
				t.Fatalf("failed to create a fake bootstrap command file %s: %v", rbeBootstrapCmd, err)
			}

			env := Environment{environ: tt.env}
			env.Set("OUT_DIR", tmpDir)
			env.Set("RBE_DIR", tmpDir)
			env.Set("RBE_output_dir", tmpDir)
			env.Set("RBE_proxy_log_dir", tmpDir)
			config := Config{&configImpl{
				environ: &env,
			}}

			rbeMetricsFilename := filepath.Join(tmpDir, rbeMetricsPBFilename)
			if config.StartReproxy() {
				d := startReproxy(ctx, config)
				if err := d.ensureRunning(config); err != nil {
					t.Fatalf("failed to start reproxy: %v", err)
				}
				if err := <-d.stop(); err != nil {
					t.Fatalf("failed to stop reproxy: %v", err)
				}
			}

			// Validate that the rbe metrics file exists if RBE is enabled.
			if _, err := os.Stat(rbeMetricsFilename); err == nil {
				if !tt.generated {
					t.Errorf("got true, want false for rbe metrics file %s to exist.", rbeMetricsFilename)
				}
			} else if os.IsNotExist(err) {
				if tt.generated {
					t.Errorf("got false, want true for rbe metrics file %s to exist.", rbeMetricsFilename)
				}
			} else {
				t.Errorf("unknown error found on checking %s exists: %v", rbeMetricsFilename, err)
			}
		})
	}
}

func TestReproxyShutdownErrors(t *testing.T) {
	// RBE is only supported on linux.
	if runtime.GOOS != "linux" {
		t.Skip("RBE is only supported on linux")
	}
	ctx := testContext()
	tests := []struct {
		description      string
		bootstrapProgram string
		expectedErr      string
	}{{
		description:      "reproxy shutdown failed",
		bootstrapProgram: "#!/bin/bash\nif [ \"$1\" = \"-shutdown\" ]; then exit 1; fi\n",
		expectedErr:      "shutdown failed",
	}}

	for _, tt := range tests {
		t.Run(tt.description, func(t *testing.T) {
			tmpDir := t.TempDir()

			rbeBootstrapCmd := filepath.Join(tmpDir, bootstrapCmd)
			if err := os.WriteFile(rbeBootstrapCmd, []byte(tt.bootstrapProgram), 0755); err != nil {
				t.Fatalf("failed to create a fake bootstrap command file %s: %v", rbeBootstrapCmd, err)
			}

			env := &Environment{}
			env.Set("USE_RBE", "true")
			env.Set("OUT_DIR", tmpDir)
			env.Set("RBE_DIR", tmpDir)

			config := Config{&configImpl{
				environ: env,
			}}

			d := startReproxy(ctx, config)
			if err := d.ensureRunning(config); err != nil {
				t.Fatalf("unexpected start error: %v", err)
			}
			err := <-d.stop()
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.expectedErr)
			}
			if !strings.Contains(err.Error(), tt.expectedErr) {
				t.Errorf("got %q, want %q to be contained in error", err.Error(), tt.expectedErr)
			}
		})
	}
}

var rbeBootstrapProgram = fmt.Sprintf("#!/bin/bash\nif [ \"$1\" = \"-shutdown\" ]; then echo 1 > $RBE_output_dir/%s; fi\n", rbeMetricsPBFilename)

func TestRBEVarsListenSize(t *testing.T) {
	for _, tt := range []struct {
		name     string
		analysis bool
		override string
		want     string
	}{
		{name: "regular build", want: "16384"},
		{name: "remote analysis", analysis: true, want: "524288"},
		{name: "regular override", override: "32768", want: "32768"},
		{name: "analysis override", analysis: true, override: "1048576", want: "1048576"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := remoteAnalysisTestConfig(t)
			config.environ.Set("SOONG_ANALYSIS_WITH_RBE", fmt.Sprint(tt.analysis))
			config.environ.Set("RBE_max_listen_size_kb", tt.override)
			if got := getRBEVars(testContext(), config)["RBE_max_listen_size_kb"]; got != tt.want {
				t.Errorf("RBE_max_listen_size_kb = %s, want %s", got, tt.want)
			}
		})
	}
}

func remoteAnalysisTestConfig(t *testing.T) Config {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("RBE is only supported on linux")
	}
	t.Chdir(t.TempDir())
	for _, name := range []string{"SOONG_DELVE", "SOONG_PROFILE_CPU", "SOONG_PROFILE_MEM"} {
		t.Setenv(name, "")
	}
	return Config{&configImpl{
		environ: &Environment{environ: []string{
			"SOONG_ANALYSIS_WITH_RBE=true", "USE_RBE=true", "USE_REWRAPPER=true",
			"RBE_server_address=unix:///test-reproxy.sock", "RBE_service_no_auth=true",
		}},
		katiSuffix: ".fixture", skipSoongTests: true,
	}}
}

func TestRemoteSoongAnalysisConfiguration(t *testing.T) {
	config := remoteAnalysisTestConfig(t)
	config.environ.Set("RBE_platform", "OSFamily=Linux,Pool=analysis")
	config.environ.Set("SOONG_ANALYSIS_RBE_INPUTS", "out/release/flags.json")
	if err := prepareRemoteSoongAnalysis(config); err != nil {
		t.Fatal(err)
	}
	clientFile := remoteexec.AnalysisClientFile(config.SoongOutDir())
	info, err := os.Stat(clientFile)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("transport file permissions: %v, %v", info, err)
	}
	factory := PrimaryBuilderFactory{name: soongBuildTag, config: config, output: config.SoongNinjaFile()}
	before := factory.primaryBuilderInvocation(config)
	if !slices.Contains(before.Args, "--rbe-analysis-client") {
		t.Fatal("primary builder has no RBE launcher")
	}
	semanticFile := remoteexec.AnalysisConfigFile(config.SoongOutDir())
	if !slices.Contains(before.Implicits, semanticFile) || !slices.Contains(before.Implicits, "out/release/flags.json") {
		t.Fatalf("analysis inputs are not graph dependencies: %v", before.Implicits)
	}
	if slices.Contains(before.Implicits, clientFile) {
		t.Fatal("transport state became a graph dependency")
	}
	oldTime := time.Unix(10, 0)
	if err := os.Chtimes(semanticFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	config.environ.Set("RBE_server_address", "unix:///new-reproxy.sock")
	if err := prepareRemoteSoongAnalysis(config); err != nil {
		t.Fatal(err)
	}
	if after := factory.primaryBuilderInvocation(config); !reflect.DeepEqual(before, after) {
		t.Fatal("reproxy restart changed the bootstrap command")
	}
	info, err = os.Stat(semanticFile)
	if err != nil || !info.ModTime().Equal(oldTime) {
		t.Fatal("reproxy restart invalidated the analysis configuration")
	}
	data, err := os.ReadFile(clientFile)
	if err != nil {
		t.Fatal(err)
	}
	var client remoteexec.AnalysisClient
	if err := json.Unmarshal(data, &client); err != nil {
		t.Fatal(err)
	}
	if client.ServerAddress != "unix:///new-reproxy.sock" || client.Platform != "OSFamily=Linux,Pool=analysis" {
		t.Fatalf("wrong transport settings: %#v", client)
	}
	config.environ.Set("SOONG_ANALYSIS_RBE_INPUTS", "out/release/other.json")
	config.environ.Set("SOONG_ANALYSIS_RBE_PLATFORM", "OSFamily=Linux,Pool=highmem")
	if err := prepareRemoteSoongAnalysis(config); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(semanticFile)
	if err != nil || info.ModTime().Equal(oldTime) {
		t.Fatal("changed analysis inputs did not invalidate the graph")
	}
	data, err = os.ReadFile(clientFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &client); err != nil || client.Platform != "OSFamily=Linux,Pool=highmem" {
		t.Fatalf("analysis platform override was ignored: %#v, %v", client, err)
	}
	for _, name := range []string{jsonModuleGraphTag, soongDocsTag} {
		factory.name = name
		if slices.Contains(factory.primaryBuilderInvocation(config).Args, "--rbe-analysis-client") {
			t.Errorf("RBE launcher added to %s", name)
		}
	}
}

func TestRemoteSoongAnalysisDisabledAndUnsupportedModes(t *testing.T) {
	for _, mode := range []string{"disabled", "rbe-disabled", "native-reapi", "no-socket", "incremental", "partial", "docs", "module-graph", "debug"} {
		t.Run(mode, func(t *testing.T) {
			config := remoteAnalysisTestConfig(t)
			switch mode {
			case "disabled":
				config.environ.Set("SOONG_ANALYSIS_WITH_RBE", "false")
			case "rbe-disabled":
				config.environ.Set("USE_RBE", "false")
			case "native-reapi":
				config.environ.Set("USE_REWRAPPER", "false")
			case "no-socket":
				config.environ.Set("RBE_server_address", "")
			case "incremental":
				config.incrementalBuildActions = true
			case "partial":
				config.partialAnalysisTargetsFromFile = "targets.txt"
			case "docs":
				config.soongDocs = true
			case "module-graph":
				config.jsonModuleGraph = true
			case "debug":
				t.Setenv("SOONG_DELVE", "1234")
			}
			if err := prepareRemoteSoongAnalysis(config); (err != nil) != (mode != "disabled") {
				t.Fatalf("mode %s: %v", mode, err)
			}
			if _, err := os.Stat(remoteexec.AnalysisClientFile(config.SoongOutDir())); !os.IsNotExist(err) {
				t.Fatalf("unsupported/disabled mode wrote transport state: %v", err)
			}
		})
	}
}
