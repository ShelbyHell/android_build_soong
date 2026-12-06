// Copyright 2026 Google LLC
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

package cc

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"android/soong/android"
)

type sharedFlagsVariable struct {
	name, value string
}

type sharedFlagsTestContext struct {
	android.ModuleContext
	variables []sharedFlagsVariable
}

func (ctx *sharedFlagsTestContext) Variable(_ android.PackageContext, name, value string) {
	ctx.variables = append(ctx.variables, sharedFlagsVariable{name, value})
}

// Keep the original lookup and registration logic as a reference for tests and benchmarks.
type concatenatedSharedFlags struct {
	NumSharedFlags int
	FlagsMap       map[string]string
}

func (sharedFlags *concatenatedSharedFlags) getOrCreate(ctx android.ModuleContext, kind, flags string) string {
	mapKey := kind + flags
	n, ok := sharedFlags.FlagsMap[mapKey]
	if !ok {
		sharedFlags.NumSharedFlags += 1
		n = strconv.Itoa(sharedFlags.NumSharedFlags)
		sharedFlags.FlagsMap[mapKey] = n
		ctx.Variable(pctx, kind+n, flags)
	}
	return n
}

func TestSharedFlagsCache(t *testing.T) {
	flags := strings.Repeat("-DREPEATED_FLAG ", 100)
	otherFlags := flags + "-DOTHER_FLAG"
	shared := SharedFlags{FlagsMap: make(map[[2]string]string)}
	reference := concatenatedSharedFlags{FlagsMap: make(map[string]string)}
	ctx, referenceCtx := &sharedFlagsTestContext{}, &sharedFlagsTestContext{}
	for _, test := range []struct {
		kind, flags, want string
	}{
		{"cFlags", flags, "1"},
		{"cFlags", strings.Clone(flags), "1"},
		{"asFlags", flags, "2"},
		{"tidyFlags", flags, "3"},
		{"exportDirs", flags, "4"},
		{"cFlags", otherFlags, "5"},
		{"cFlags", flags, "1"},
		{"asFlags", otherFlags, "6"},
	} {
		got := shared.getOrCreate(ctx, test.kind, test.flags)
		android.AssertStringEquals(t, test.kind+" suffix", test.want, got)
		android.AssertStringEquals(t, "original suffix", reference.getOrCreate(referenceCtx, test.kind, test.flags), got)
	}
	android.AssertIntEquals(t, "shared flags counter", 6, shared.NumSharedFlags)
	android.AssertIntEquals(t, "cache entries", 6, len(shared.FlagsMap))
	android.AssertDeepEquals(t, "variable registration order and values", []sharedFlagsVariable{
		{"cFlags1", flags},
		{"asFlags2", flags},
		{"tidyFlags3", flags},
		{"exportDirs4", flags},
		{"cFlags5", otherFlags},
		{"asFlags6", otherFlags},
	}, ctx.variables)
	android.AssertDeepEquals(t, "original variable registrations", referenceCtx.variables, ctx.variables)
}

var sharedFlagsResult string

func TestSharedFlagsCacheHitAllocs(t *testing.T) {
	ctx := &sharedFlagsTestContext{}
	shared := SharedFlags{FlagsMap: make(map[[2]string]string)}
	flags := strings.Repeat("-DREPEATED_FLAG ", 100)
	shared.getOrCreate(ctx, "cFlags", flags)
	flags = strings.Clone(flags)
	allocs := testing.AllocsPerRun(1000, func() {
		sharedFlagsResult = shared.getOrCreate(ctx, "cFlags", flags)
	})
	if allocs != 0 {
		t.Errorf("warmed cache lookup allocated %g times, want 0", allocs)
	}
	android.AssertIntEquals(t, "only first use registers a variable", 1, len(ctx.variables))
}

func TestSharedFlagsBuildActions(t *testing.T) {
	for _, test := range []struct {
		name          string
		srcs          []string
		tidy          bool
		asFlagPadding int
		asFlagsLength int
		// Each variable must be reused by all the listed build rules.
		uses map[string][]string
	}{
		{
			name: "single source",
			srcs: []string{"a.c"},
		},
		{
			name:          "multiple languages",
			srcs:          []string{"c1.c", "c2.c", "cpp1.cpp", "cpp2.cpp", "s1.S", "s2.S", "asm1.asm", "asm2.asm"},
			asFlagPadding: 80,
			uses: map[string][]string{
				"cFlags1":  {"obj/c1.o", "obj/c2.o"},
				"cFlags2":  {"obj/cpp1.o", "obj/cpp2.o"},
				"cFlags3":  {"obj/s1.o", "obj/s2.o"},
				"asFlags4": {"obj/asm1.o", "obj/asm2.o"},
			},
		},
		{
			name: "single source with tidy",
			srcs: []string{"a.c"},
			tidy: true,
			uses: map[string][]string{
				"cFlags1":    {"obj/a.o", "obj/a.tidy"},
				"tidyFlags2": {"obj/a.tidy"},
			},
		},
		{
			name:          "flags below sharing threshold",
			srcs:          []string{"asm1.asm", "asm2.asm"},
			asFlagPadding: 43,
			asFlagsLength: 59,
		},
		{
			name:          "flags at sharing threshold",
			srcs:          []string{"asm1.asm", "asm2.asm"},
			asFlagPadding: 44,
			asFlagsLength: 60,
			uses: map[string][]string{
				"asFlags1": {"obj/asm1.o", "obj/asm2.o"},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fs := android.MockFS{}
			for _, src := range test.srcs {
				fs[src] = nil
			}
			result := android.GroupFixturePreparers(
				prepareForCcTest,
				fs.AddToFixture(),
			).RunTestWithBp(t, fmt.Sprintf(`
				cc_library_static {
					name: "libsharedflags",
					srcs: ["%s"],
					cflags: ["-DCOMMON=%s"],
					conlyflags: ["-DC_ONLY"],
					cppflags: ["-DCPP_ONLY"],
					asflags: ["-DASSEMBLY=%s"],
					tidy: %t,
					tidy_flags: ["-header-filter=%s"],
				}
			`, strings.Join(test.srcs, `", "`), strings.Repeat("x", 80),
				strings.Repeat("y", test.asFlagPadding), test.tidy, strings.Repeat("z", 80)))

			module := result.ModuleForTests(t, "libsharedflags", "android_arm64_armv8-a_static")
			variables := module.VariablesForTestsRelativeToTop()
			for name := range variables {
				switch strings.TrimRight(name, "0123456789") {
				case "cFlags", "asFlags", "tidyFlags", "exportDirs":
				default:
					delete(variables, name)
				}
			}
			android.AssertIntEquals(t, "registered shared flags", len(test.uses), len(variables))
			android.AssertIntEquals(t, "shared flags counter", len(test.uses), module.Module().(*Module).sharedFlags.NumSharedFlags)
			for name, outputs := range test.uses {
				arg := strings.TrimRight(name, "0123456789")
				for _, output := range outputs {
					android.AssertStringEquals(t, name+" in "+output,
						variables[name], module.Output(output).Args[arg])
				}
			}
			if test.asFlagsLength != 0 {
				android.AssertIntEquals(t, "assembly flags length", test.asFlagsLength,
					len(module.Output("obj/asm1.o").Args["asFlags"]))
			}
		})
	}
}

var sharedFlagsCache SharedFlags
var concatenatedSharedFlagsCache concatenatedSharedFlags

func BenchmarkSharedFlags(b *testing.B) {
	for _, size := range []int{60, 1024, 16384} {
		flags := strings.Repeat("x", size)
		// Equal contents with different backing storage also exercise string equality.
		lookupFlags := strings.Clone(flags)
		b.Run(fmt.Sprintf("Repeated/%d/Concatenated", size), func(b *testing.B) {
			ctx := &sharedFlagsTestContext{}
			shared := concatenatedSharedFlags{FlagsMap: make(map[string]string)}
			shared.getOrCreate(ctx, "cFlags", flags)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				sharedFlagsResult = "$" + "cFlags" + shared.getOrCreate(ctx, "cFlags", lookupFlags)
			}
		})
		b.Run(fmt.Sprintf("Repeated/%d/Composite", size), func(b *testing.B) {
			ctx := &sharedFlagsTestContext{}
			shared := SharedFlags{FlagsMap: make(map[[2]string]string)}
			shared.getOrCreate(ctx, "cFlags", flags)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				sharedFlagsResult = "$" + "cFlags" + shared.getOrCreate(ctx, "cFlags", lookupFlags)
			}
		})

		// A fresh module with sixteen distinct flag sets includes cache misses, map
		// creation/growth, registration, and construction of Ninja references.
		// Retain each cache globally so its map cannot be stack allocated.
		var requests []sharedFlagsVariable
		for i := 0; i < 16; i++ {
			requests = append(requests, sharedFlagsVariable{"cFlags", flags + strconv.Itoa(i)})
		}
		b.Run(fmt.Sprintf("NewModule16Sets/%d/Concatenated", size), func(b *testing.B) {
			ctx := &sharedFlagsTestContext{variables: make([]sharedFlagsVariable, 0, len(requests))}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx.variables = ctx.variables[:0]
				shared := concatenatedSharedFlags{FlagsMap: make(map[string]string)}
				for _, request := range requests {
					sharedFlagsResult = "$" + request.name + shared.getOrCreate(ctx, request.name, request.value)
				}
				concatenatedSharedFlagsCache = shared
			}
		})
		b.Run(fmt.Sprintf("NewModule16Sets/%d/Composite", size), func(b *testing.B) {
			ctx := &sharedFlagsTestContext{variables: make([]sharedFlagsVariable, 0, len(requests))}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx.variables = ctx.variables[:0]
				shared := SharedFlags{FlagsMap: make(map[[2]string]string)}
				for _, request := range requests {
					sharedFlagsResult = "$" + request.name + shared.getOrCreate(ctx, request.name, request.value)
				}
				sharedFlagsCache = shared
			}
		})
	}
}
