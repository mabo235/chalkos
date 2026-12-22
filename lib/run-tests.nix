# A script that runs a Go test command. It also fails if a test was skipped or none passed, because
# tests skip when a tool or variable is missing.
command: ''
  set -o pipefail
  ${command} 2>&1 | tee "$TMPDIR/test.log"
  if grep -q -- '--- SKIP' "$TMPDIR/test.log"; then
    echo "error: a test was skipped" >&2
    exit 1
  fi
  if ! grep -q -- '--- PASS' "$TMPDIR/test.log"; then
    echo "error: no test ran" >&2
    exit 1
  fi
''
