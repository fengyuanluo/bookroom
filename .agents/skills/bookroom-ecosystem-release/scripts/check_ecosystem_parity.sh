#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEFAULT_ROOT="$(cd "${SCRIPT_DIR}/../../../../.." && pwd)"
ROOT_DIR="${BOOKROOM_ECOSYSTEM_ROOT:-$DEFAULT_ROOT}"

usage() {
  cat <<'EOF'
Verify BookRoom 4-repo ecosystem contract & golden-vector parity.

Usage:
  check_ecosystem_parity.sh [--root <apps_dir>] [--help]

Options:
  --root <dir>   Parent directory containing bookroom-sdk, BookRoom,
                 bookroom-search, and BookRoom-Reader
                 (default: $BOOKROOM_ECOSYSTEM_ROOT or auto-detected parent dir)
  --help, -h     Show this help message

Checks performed:
  1. Byte parity: bookroom-sdk/testdata/golden_vectors.json ==
     BookRoom-Reader/apps/readest-app/src/__tests__/services/search/golden_vectors.json
     (plus JSON validity of BookRoom/internal/library/testdata/golden_vectors.json)
  2. OpenAPI schema sync (-check): BookRoom/api/openapi.yaml (-exclude StreamFrame)
  3. OpenAPI schema sync (-check): bookroom-search/api/openapi.yaml
  4. Reader TS contract drift (--check):
     BookRoom-Reader/apps/readest-app/scripts/generate-bookroom-contract.mjs --check
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --root)
      if [[ $# -lt 2 || -z "$2" ]]; then
        echo "error: --root requires a directory argument" >&2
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

GO_BIN="${GO:-$(command -v go || true)}"
if [[ -z "$GO_BIN" && -x /opt/go/bin/go ]]; then
  GO_BIN="/opt/go/bin/go"
fi
if [[ -z "$GO_BIN" ]]; then
  echo "error: 'go' binary not found in PATH or /opt/go/bin/go" >&2
  exit 1
fi
if ! command -v node >/dev/null 2>&1; then
  echo "error: 'node' is required for BookRoom-Reader contract check" >&2
  exit 1
fi

SDK_DIR="$ROOT_DIR/bookroom-sdk"
SRV_DIR="$ROOT_DIR/BookRoom"
BRS_DIR="$ROOT_DIR/bookroom-search"
CLI_DIR="$ROOT_DIR/BookRoom-Reader"

for d in "$SDK_DIR" "$SRV_DIR" "$BRS_DIR" "$CLI_DIR"; do
  if [[ ! -d "$d" ]]; then
    echo "error: missing repo directory: $d" >&2
    exit 1
  fi
done

echo "==> Root workspace: $ROOT_DIR"

SDK_GOLDEN="$SDK_DIR/testdata/golden_vectors.json"
CLI_GOLDEN="$CLI_DIR/apps/readest-app/src/__tests__/services/search/golden_vectors.json"
SRV_GOLDEN="$SRV_DIR/internal/library/testdata/golden_vectors.json"

echo "[1/4] Checking cross-language golden_vectors.json byte parity..."
if ! cmp -s "$SDK_GOLDEN" "$CLI_GOLDEN"; then
  echo "FAIL: golden_vectors.json differs between bookroom-sdk and BookRoom-Reader" >&2
  exit 1
fi
if command -v python3 >/dev/null 2>&1; then
  python3 -m json.tool "$SRV_GOLDEN" >/dev/null
fi
echo "PASS: SDK <-> Reader golden_vectors.json identical; BookRoom golden_vectors.json valid JSON"

echo "[2/4] Checking BookRoom OpenAPI sync against bookroom-sdk/schema/common.openapi.yaml..."
(cd "$SDK_DIR" && "$GO_BIN" run ./cmd/sync-openapi -check -target "$SRV_DIR/api/openapi.yaml" -exclude StreamFrame)

echo "[3/4] Checking bookroom-search OpenAPI sync against bookroom-sdk/schema/common.openapi.yaml..."
(cd "$SDK_DIR" && "$GO_BIN" run ./cmd/sync-openapi -check -target "$BRS_DIR/api/openapi.yaml")

echo "[4/4] Checking BookRoom-Reader contract.gen.ts against SRV + BRS OpenAPI specs..."
(cd "$CLI_DIR/apps/readest-app" && node scripts/generate-bookroom-contract.mjs --check)

echo "ALL 4 ECOSYSTEM PARITY CHECKS PASSED."
