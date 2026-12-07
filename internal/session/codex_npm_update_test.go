//go:build darwin || linux

package session

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartupUpdatesNPMPackageOnlyAfterVerification(t *testing.T) {
	for _, tc := range []struct {
		name, failure, want string
		wantErr             bool
	}{
		{"successful update", "", "codex-cli 0.2.0", false},
		{"already current", "current", "codex-cli 0.1.0", false},
		{"partial npm install", "partial", "codex-cli 0.1.0", true},
		{"staged binary cannot start", "broken", "codex-cli 0.1.0", true},
		{"rollback when published binary cannot start", "rollback", "codex-cli 0.1.0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := t.TempDir()
			packageDir := filepath.Join(prefix, "lib", "node_modules", codexNPMPackage)
			binDir := filepath.Join(prefix, "bin")
			executable := filepath.Join(binDir, "codex")
			writeScript := func(path, script string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			entry := filepath.Join(packageDir, "bin", "codex.js")
			writeScript(entry, "echo 'codex-cli 0.1.0'")
			writeScript(filepath.Join(binDir, "npm"), `
set -eu
if [ "$1" = view ]; then
  if [ "$IRIS_TEST_CODEX_UPDATE_FAILURE" = current ]; then echo 0.1.0; else echo 0.2.0; fi
  exit 0
fi
[ "$IRIS_TEST_CODEX_UPDATE_FAILURE" != current ]
[ "$1 $2 $3" = "install --global --prefix" ]
if [ "$IRIS_TEST_CODEX_UPDATE_FAILURE" = partial ]; then
  echo 'npm warn tar TAR_ENTRY_ERROR ENOSPC: no space left on device'
  exit 0
fi
stage="$4"
entry="$stage/lib/node_modules/@openai/codex/bin/codex.js"
mkdir -p "$stage/bin" "$(dirname "$entry")"
cat > "$entry" <<'SCRIPT'
#!/bin/sh
case "$IRIS_TEST_CODEX_UPDATE_FAILURE" in
  broken) exit 1 ;;
  rollback) case "$0" in */.iris-codex-update-*/*) ;; *) exit 1 ;; esac ;;
esac
echo 'startup warning on stderr' >&2
echo 'codex-cli 0.2.0'
SCRIPT
chmod +x "$entry"
ln -s ../lib/node_modules/@openai/codex/bin/codex.js "$stage/bin/codex"
`)
			if err := os.Symlink(entry, executable); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+"/usr/bin:/bin")
			t.Setenv("IRIS_TEST_CODEX_UPDATE_FAILURE", tc.failure)

			results := UpgradeAgentCLIsOnStartup(context.Background(), nil, AgentConfig{Kind: "codex"})
			if len(results) != 1 || codexVersionLine(results[0].AfterVersion) != tc.want || (results[0].Err != nil) != tc.wantErr {
				t.Fatalf("upgrade results = %#v, want %q", results, tc.want)
			}
			if tc.failure == "partial" && !strings.Contains(results[0].Output, "ENOSPC") {
				t.Fatalf("upgrade did not report the npm failure: %#v", results[0])
			}
			if link, err := os.Readlink(executable); err != nil || link != entry {
				t.Fatalf("Codex launcher points to %q, err=%v", link, err)
			}
			stages, err := filepath.Glob(filepath.Join(filepath.Dir(packageDir), ".iris-codex-update-*"))
			if err != nil || len(stages) != 0 {
				t.Fatalf("staging directories = %v, err=%v", stages, err)
			}
		})
	}
}
