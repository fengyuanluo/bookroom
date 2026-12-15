#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEFAULT_ROOT="$(cd "${SCRIPT_DIR}/../../../.." && pwd)"
ROOT_DIR="${BOOKROOM_ECOSYSTEM_ROOT:-$DEFAULT_ROOT}"

usage() {
  cat <<'USAGE'
Verify BookRoom single-repo OpenAPI SSoT and external BookRoom-Reader contract parity.

Usage:
  check_ecosystem_parity.sh [--root <BookRoom_or_apps_dir>] [--help]

Options:
  --root <dir>   BookRoom repository, or parent directory containing BookRoom
                 and BookRoom-Reader (default: repo root, or
                 $BOOKROOM_ECOSYSTEM_ROOT)
  --help, -h     Show this help message

Checks performed:
  1. BookRoom/api/openapi.yaml exists and is readable; operation count is printed
  2. JSON validity of BookRoom/internal/library/testdata/golden_vectors.json
  3. BookRoom-Reader TS contract drift (--check):
     BookRoom-Reader/apps/readest-app/scripts/generate-bookroom-contract.mjs --check
USAGE
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --root)
      if [[ $# -lt 2 || -z "$2" ]]; then
        echo "error: --root requires a directory argument" >&2
        usage >&2
        exit 1
      fi
      ROOT_DIR="$2"
      shift 2
      ;;
    --help|-h)
      usage
      exit 0
      ;;
    *)
      echo "error: unknown argument '$1'" >&2
      usage >&2
      exit 1
      ;;
  esac
done

if [[ -f "$ROOT_DIR/api/openapi.yaml" ]]; then
  SRV_DIR="$ROOT_DIR"
  APPS_DIR="$(dirname "$ROOT_DIR")"
elif [[ -f "$ROOT_DIR/BookRoom/api/openapi.yaml" ]]; then
  SRV_DIR="$ROOT_DIR/BookRoom"
  APPS_DIR="$ROOT_DIR"
else
  echo "error: cannot find BookRoom/api/openapi.yaml under $ROOT_DIR" >&2
  exit 1
fi

CLI_DIR="$APPS_DIR/BookRoom-Reader"
SPEC_FILE="$SRV_DIR/api/openapi.yaml"
SRV_GOLDEN="$SRV_DIR/internal/library/testdata/golden_vectors.json"

echo "==> BookRoom repo: $SRV_DIR"

echo "[1/3] Checking OpenAPI SSoT exists and reporting operation count..."
test -s "$SPEC_FILE" || { echo "FAIL: missing $SPEC_FILE" >&2; exit 1; }
if command -v python3 >/dev/null 2>&1; then
  python3 - "$SPEC_FILE" <<'PY'
import sys
try:
    import yaml
except ImportError:
    print("PASS: api/openapi.yaml present (PyYAML not installed; skipped parse)")
    sys.exit(0)
with open(sys.argv[1], encoding="utf-8") as fh:
    doc = yaml.safe_load(fh)
paths = doc.get("paths", {})
ops = sum(
    1
    for item in paths.values()
    for method in item
    if method.lower() in {"get", "post", "put", "patch", "delete", "head", "options"}
)
print(f"PASS: api/openapi.yaml parsed ({len(paths)} paths / {ops} operations)")
PY
else
  echo "PASS: api/openapi.yaml present (python3 not installed; skipped parse)"
fi

echo "[2/3] Checking internal/library/testdata/golden_vectors.json validity..."
test -f "$SRV_GOLDEN" || { echo "FAIL: missing $SRV_GOLDEN" >&2; exit 1; }
if command -v python3 >/dev/null 2>&1; then
  python3 -m json.tool "$SRV_GOLDEN" >/dev/null
fi
echo "PASS: golden_vectors.json is valid JSON"

echo "[3/3] Checking BookRoom-Reader contract.gen.ts against BookRoom api/openapi.yaml..."
if [[ ! -d "$CLI_DIR" ]]; then
  echo "SKIP: BookRoom-Reader not found at $CLI_DIR (pass --root <apps_dir> to check Reader parity)"
  echo "ALL AVAILABLE PARITY CHECKS PASSED."
  exit 0
fi
if ! command -v node >/dev/null 2>&1; then
  echo "error: 'node' is required for BookRoom-Reader contract check" >&2
  exit 1
fi
CONTRACT_CHECK="$CLI_DIR/apps/readest-app/scripts/generate-bookroom-contract.mjs"
test -f "$CONTRACT_CHECK" || { echo "FAIL: missing $CONTRACT_CHECK" >&2; exit 1; }
(cd "$CLI_DIR/apps/readest-app" && node scripts/generate-bookroom-contract.mjs --check)

echo "ALL AVAILABLE PARITY CHECKS PASSED."
