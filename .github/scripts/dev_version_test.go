package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSourceBuildVersions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Make/shell entrypoints require POSIX command fixtures")
	}
	root := t.TempDir()
	for _, dir := range []string{"tools", "scripts", "web/node_modules"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"Makefile", "build.sh", "scripts/dev-version.sh"} {
		source, err := os.ReadFile(filepath.Join("../..", name))
		if err != nil {
			t.Fatal(err)
		}
		writeReleaseFile(t, filepath.Join(root, name), source)
	}
	for _, name := range []string{"web/package.json", "web/package-lock.json", "web/node_modules/.waza-deps-stamp"} {
		writeReleaseFile(t, filepath.Join(root, name), nil)
	}
	writeReleaseFile(t, filepath.Join(root, "version.txt"), []byte("1.2.3\n"))
	writeReleaseFile(t, filepath.Join(root, "tools/npm"), []byte("#!/bin/sh\nexit 0\n"))
	writeReleaseFile(t, filepath.Join(root, "tools/go"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$WAZA_BUILD_ARGS\"\n"))
	writeReleaseFile(t, filepath.Join(root, "tools/git"), []byte(`#!/bin/sh
case "$*" in
  'describe --tags --match v[0-9]* --long --dirty')
    [ -n "$WAZA_TEST_TAG" ] || exit 1
    printf '%s\n' "$WAZA_TEST_TAG" ;;
  'describe --always --dirty')
    [ -n "$WAZA_TEST_REVISION" ] || exit 1
    printf '%s\n' "$WAZA_TEST_REVISION" ;;
  'rev-parse HEAD') printf 'abcdef01\n' ;;
  *) exit 64 ;;
esac
`))
	var env []string
	for _, setting := range os.Environ() {
		if !strings.HasPrefix(setting, "VERSION=") && !strings.HasPrefix(setting, "MAKEFLAGS=") &&
			!strings.HasPrefix(setting, "MAKEOVERRIDES=") {
			env = append(env, setting)
		}
	}
	for _, tc := range []struct{ name, tag, revision, override, want string }{
		{"tag", "v1.2.3-0-gabcdef01", "", "", "1.2.3-0-gabcdef01-dev"},
		{"ahead", "v1.2.3-7-gabcdef01", "", "", "1.2.3-7-gabcdef01-dev"},
		{"dirty", "v1.2.3-7-gabcdef01-dirty", "", "", "1.2.3-7-gabcdef01-dirty-dev"},
		{"no-tags", "", "abcdef01", "", "1.2.3-abcdef01-dev"},
		{"no-tags-dirty", "", "abcdef01-dirty", "", "1.2.3-abcdef01-dirty-dev"},
		{"no-git", "", "", "", "1.2.3-unknown-dev"},
		{"release", "", "", "2.0.0", "2.0.0"},
		{"prerelease", "", "", "2.0.0-rc.1", "2.0.0-rc.1"},
	} {
		for _, entry := range [][]string{{"make", "build"}, {"make", "install"}, {"bash", "build.sh"}} {
			t.Run(tc.name+"/"+strings.Join(entry, "-"), func(t *testing.T) {
				assertSourceBuildVersion(t, root, env, entry, tc.tag, tc.revision, tc.override, tc.want)
			})
		}
	}
}

// assertSourceBuildVersion runs one build entry point in root with fake git and
// go binaries and requires the exact linker version stamp.
func assertSourceBuildVersion(t *testing.T, root string, env, entry []string, tag, revision, override, want string) {
	t.Helper()
	argsPath := filepath.Join(root, "args")
	cmd := exec.CommandContext(t.Context(), entry[0], entry[1:]...)
	cmd.Dir = root
	cmd.Env = append(append([]string{}, env...),
		"PATH="+filepath.Join(root, "tools")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"WAZA_BUILD_ARGS="+argsPath, "WAZA_TEST_TAG="+tag, "WAZA_TEST_REVISION="+revision,
		"PLATFORM=linux/amd64", "OUTPUT_DIR="+filepath.Join(root, "bin"), "REQUIRE_RELEASE_ADMISSION=0")
	if override != "" {
		cmd.Env = append(cmd.Env, "VERSION="+override)
		if entry[0] == "make" {
			cmd.Env = append(cmd.Env, "VERSION=must-not-win")
			cmd.Args = append(cmd.Args, "VERSION="+override)
		}
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %v\n%s", cmd.Args, err, out)
	}
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ReplaceAll(string(args), "'", ""), "-X main.version="+want+"\n") {
		t.Fatalf("want exact version %q in build arguments:\n%s", want, args)
	}
}
