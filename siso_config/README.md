# Siso config

This directory tells Siso how to handle RBE for the various Ninja rules.
It provides the configuration needed for supported projects in AOSP to use RBE,
 either via `rewrapper` or using Siso's native RBE support.

If `SISO_CONFIG_DIR` is set to:
- `${OUT_DIR}/siso_config`, that directory is used as-is.
- any other directory, `${OUT_DIR}/siso_config` is constructed with:
  - `${OUT_DIR}/siso_config/main` is a symlink to this directory.
  - `${OUT_DIR}/siso_config/extension` is a symlink to `${SISO_CONFIG_DIR}`.
  - `${SISO_CONFIG_DIR}/main.star` must contain a module "extension", similar
    to the "main" module in `build/soong/siso_config/main.star`

See Siso documentation for
[starlark config](https://chromium.googlesource.com/build/+/refs/heads/main/siso/docs/starlark_config.md)
for more details.

## Remote Soong analysis (experimental)

`SOONG_ANALYSIS_WITH_RBE=true` sends the primary `soong_build` analysis to
reclient. This includes the step described as `analyzing Android.bp files and
generating ninja file`, as well as the Ninja shards and other files produced
during that analysis. It uses the reproxy that Soong starts for the rest of the
build.

Enable it in an already configured RBE shell before starting the build:

```sh
export SOONG_NINJA=siso
export USE_RBE=true
export USE_REWRAPPER=true
export RBE_DIR=prebuilts/remoteexecution-client/buildbuddyfix
export SOONG_ANALYSIS_WITH_RBE=true
unset USE_RBEPROXY NOSTART_RBE
```

Keep the existing reproxy service and authentication settings. Siso runs the
launcher locally, and the launcher submits one remote action through
`rewrapper` with the generic `type=tool,shallow=true` labels. Reclient uses the
`tool` label to select an input processor, so it cannot contain a custom analysis
name. Execution errors fail the analysis; there is no local fallback.
Native Siso REAPI is disabled for bootstrap when using rewrapper.

The first run can upload a substantial part of the checkout. Analysis plugins
read source metadata and glob source files, so the action includes regular
source files under nonhidden top-level entries, including untracked files.
Checkout metadata (`.git`, `.repo`), hidden top-level configuration and unrelated
build outputs are excluded. Subsequent runs can reuse source contents in CAS,
but action result caching is disabled. Upload time can outweigh the time saved
by moving analysis off the build host.

The local reproxy request limit defaults to 512 MiB in this mode to accommodate
the full input list. An explicit `RBE_max_listen_size_kb` overrides that default.

Product variables, the available environment and module file lists are included
as setup inputs. Existing file paths under `OUT_DIR` referenced by product
variables are included too. For additional generated prerequisites, specify
existing paths relative to the source root, separated by whitespace:

```sh
export SOONG_ANALYSIS_RBE_INPUTS="out/generated/product-config.json"
```

Directories in that setting are included recursively. The analysis output
directory under `out/soong/.rbe-analysis` is always excluded from inputs except
for the worker request and explicitly staged source files. The local client
settings and reproxy socket are not sent to the worker. Changing the socket
does not invalidate the graph; changing extra inputs or the analysis platform
does.

The remote worker needs enough memory for the complete Soong graph. The default
platform comes from `RBE_platform`; `SOONG_ANALYSIS_RBE_PLATFORM` can override it
with a reclient platform specification to select a different pool or execution
image for analysis.

This mode currently supports Linux and full graph analysis. `OUT_DIR` must be
inside the physical source tree and cannot be a symlink. Restored output parents
must also be directories without symlinks. Input symlinks are recreated on the
worker without uploading their targets separately; targets outside the checkout
must be available in the execution image. Module graph and documentation modes,
partial analysis, debugging and profiling are rejected.

When a release enables incremental analysis by default, remote analysis selects
full graph analysis automatically. An explicit `SOONG_INCREMENTAL_ANALYSIS=true`
or `--incremental-build-actions` is a conflict: set
`SOONG_INCREMENTAL_ANALYSIS=false` and remove that command-line flag. Configuration
errors list the active incompatible settings.

The worker rebases setup paths to its execution root, then returns an archive of
new or changed analysis outputs. The client validates and stages the archive,
preserves identical side outputs and installs the main Ninja file last. Binary
glob caches are decoded and reencoded when relocating paths. An unrecognized
binary output containing worker paths causes an error instead of being rewritten
as text. Unset `SOONG_ANALYSIS_WITH_RBE` to return to local analysis.
