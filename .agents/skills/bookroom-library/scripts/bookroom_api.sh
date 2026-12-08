#!/usr/bin/env bash
set -euo pipefail

UA="${BOOKROOM_USER_AGENT:-BookRoom-Skill-CLI/1.0}"

usage() {
  cat <<'EOF'
BookRoom /api/v1 API helper

Environment:
  BOOKROOM_URL         Base server URL (required for network calls, e.g. http://127.0.0.1:8080)
  BOOKROOM_TOKEN       Bearer access token (from `login`)
  BOOKROOM_USER        Username or email (for `login`)
  BOOKROOM_PASSWORD    Password (for `login`)
  BOOKROOM_USER_AGENT  Custom User-Agent header (default: BookRoom-Skill-CLI/1.0)

Commands:
  login                                  Authenticate and print token JSON
  search <query> [limit] [format]        Search works (`GET /api/v1/books`)
  works <workId|duplicates>              Inspect a work or scan duplicate works (admin)
  shelves                                List user shelf tree (`GET /api/v1/shelves`)
  upload <file> [shelf] [workId]         Upload a book (`POST /api/v1/books`)
  import-url <url> [shelf] [workId]      Import a book by URL (`POST /api/v1/books/import`)
  stats [summary|daily|books] [tz]       Query reading stats (default tz: UTC)
  scrape-test <providerId> [title]       Run isolated probe on a metadata provider (admin)
  devices <list|create <name>>           List or mint a KOReader/OPDS device key
  --help, -h                             Show this help message
EOF
}

need_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "error: required command '$1' not found in PATH" >&2
    exit 1
  fi
}

require_base_url() {
  if [[ -z "${BOOKROOM_URL:-}" ]]; then
    echo "error: BOOKROOM_URL is not set (e.g. export BOOKROOM_URL=http://127.0.0.1:8080)" >&2
    exit 1
  fi
  BASE_URL="${BOOKROOM_URL%/}"
}

require_token() {
  if [[ -z "${BOOKROOM_TOKEN:-}" ]]; then
    echo "error: BOOKROOM_TOKEN is not set; run 'login' and export BOOKROOM_TOKEN" >&2
    exit 1
  fi
}

http_request() {
  local method="$1"
  local url="$2"
  shift 2
  local resp status body
  resp=$(curl -sS -X "$method" -A "$UA" -w $'\n__HTTP_CODE__:%{http_code}' "$@" "$url")
  status="${resp##*$'\n'__HTTP_CODE__:}"
  body="${resp%$'\n'__HTTP_CODE__:*}"
  if [[ ! "$status" =~ ^2[0-9][0-9]$ ]]; then
    echo "HTTP $status from $method $url" >&2
    printf '%s\n' "$body" >&2
    return 1
  fi
  printf '%s\n' "$body"
}

cmd_login() {
  need_cmd python3
  require_base_url
  local user="${BOOKROOM_USER:-}"
  local pass="${BOOKROOM_PASSWORD:-}"
  if [[ -z "$user" || -z "$pass" ]]; then
    echo "error: set BOOKROOM_USER and BOOKROOM_PASSWORD for login" >&2
    exit 1
  fi
  local payload
  payload=$(python3 -c 'import json,sys; print(json.dumps({"username": sys.argv[1], "password": sys.argv[2]}))' "$user" "$pass")
  http_request POST "${BASE_URL}/api/v1/auth/login" \
    -H 'Content-Type: application/json' \
    -d "$payload"
}

cmd_search() {
  local q="${1:-}"
  local limit="${2:-20}"
  local fmt="${3:-}"
  require_base_url
  require_token
  local args=(
    -G
    -H "Authorization: Bearer ${BOOKROOM_TOKEN}"
    --data-urlencode "limit=${limit}"
  )
  if [[ -n "$q" ]]; then
    args+=(--data-urlencode "q=${q}")
  fi
  if [[ -n "$fmt" ]]; then
    args+=(--data-urlencode "format=${fmt}")
  fi
  http_request GET "${BASE_URL}/api/v1/books" "${args[@]}"
}

cmd_works() {
  local arg="${1:-}"
  require_base_url
  require_token
  if [[ -z "$arg" ]]; then
    echo "usage: bookroom_api.sh works <workId|duplicates>" >&2
    exit 1
  fi
  if [[ "$arg" == "duplicates" ]]; then
    http_request GET "${BASE_URL}/api/v1/works/duplicates?limit=20" \
      -H "Authorization: Bearer ${BOOKROOM_TOKEN}"
  else
    http_request GET "${BASE_URL}/api/v1/works/${arg}" \
      -H "Authorization: Bearer ${BOOKROOM_TOKEN}"
  fi
}

cmd_shelves() {
  require_base_url
  require_token
  http_request GET "${BASE_URL}/api/v1/shelves" \
    -H "Authorization: Bearer ${BOOKROOM_TOKEN}"
}

cmd_upload() {
  local file="${1:-}"
  local shelf="${2:-}"
  local work_id="${3:-}"
  if [[ -z "$file" || ! -f "$file" ]]; then
    echo "error: give an existing book file path" >&2
    exit 1
  fi
  require_base_url
  require_token
  local form=(-F "file=@${file}")
  if [[ -n "$shelf" ]]; then
    form+=(-F "shelf=${shelf}")
  fi
  if [[ -n "$work_id" ]]; then
    form+=(-F "workId=${work_id}")
  fi
  http_request POST "${BASE_URL}/api/v1/books" \
    -H "Authorization: Bearer ${BOOKROOM_TOKEN}" \
    "${form[@]}"
}

cmd_import_url() {
  local src_url="${1:-}"
  local shelf="${2:-}"
  local work_id="${3:-}"
  if [[ -z "$src_url" ]]; then
    echo "usage: bookroom_api.sh import-url <url> [shelf] [workId]" >&2
    exit 1
  fi
  need_cmd python3
  require_base_url
  require_token
  local payload
  payload=$(python3 - "$src_url" "$shelf" "$work_id" <<'PY'
import json, sys
body = {"url": sys.argv[1]}
if sys.argv[2]:
    body["shelf"] = sys.argv[2]
if sys.argv[3]:
    body["workId"] = sys.argv[3]
print(json.dumps(body))
PY
)
  http_request POST "${BASE_URL}/api/v1/books/import" \
    -H "Authorization: Bearer ${BOOKROOM_TOKEN}" \
    -H 'Content-Type: application/json' \
    -d "$payload"
}

cmd_stats() {
  local kind="${1:-summary}"
  local tz="${2:-UTC}"
  require_base_url
  require_token
  case "$kind" in
    summary|daily|books) ;;
    *)
      echo "error: stats subcommand must be summary, daily, or books (got: $kind)" >&2
      exit 1
      ;;
  esac
  http_request GET "${BASE_URL}/api/v1/stats/${kind}" \
    -G \
    -H "Authorization: Bearer ${BOOKROOM_TOKEN}" \
    --data-urlencode "tz=${tz}"
}

cmd_scrape_test() {
  local provider="${1:-}"
  local title="${2:-}"
  if [[ -z "$provider" ]]; then
    echo "usage: bookroom_api.sh scrape-test <providerId> [title]" >&2
    exit 1
  fi
  need_cmd python3
  require_base_url
  require_token
  local payload
  payload=$(python3 - "$title" <<'PY'
import json, sys
body = {"fetchDetail": True, "probeCover": True}
if sys.argv[1]:
    body["title"] = sys.argv[1]
print(json.dumps(body))
PY
)
  http_request POST "${BASE_URL}/api/v1/metadata/providers/${provider}/test" \
    -H "Authorization: Bearer ${BOOKROOM_TOKEN}" \
    -H 'Content-Type: application/json' \
    -d "$payload"
}

cmd_devices() {
  local sub="${1:-list}"
  local name="${2:-}"
  require_base_url
  require_token
  case "$sub" in
    list)
      http_request GET "${BASE_URL}/api/v1/devices" \
        -H "Authorization: Bearer ${BOOKROOM_TOKEN}"
      ;;
    create)
      if [[ -z "$name" ]]; then
        echo "usage: bookroom_api.sh devices create <device-name>" >&2
        exit 1
      fi
      need_cmd python3
      local payload
      payload=$(python3 -c 'import json,sys; print(json.dumps({"name": sys.argv[1]}))' "$name")
      http_request POST "${BASE_URL}/api/v1/devices" \
        -H "Authorization: Bearer ${BOOKROOM_TOKEN}" \
        -H 'Content-Type: application/json' \
        -d "$payload"
      ;;
    *)
      echo "error: devices subcommand must be 'list' or 'create'" >&2
      exit 1
      ;;
  esac
}

main() {
  if [[ $# -eq 0 ]]; then
    usage
    exit 0
  fi
  need_cmd curl
  local cmd="$1"
  shift
  case "$cmd" in
    --help|-h|help) usage ;;
    login) cmd_login "$@" ;;
    search) cmd_search "$@" ;;
    works) cmd_works "$@" ;;
    shelves) cmd_shelves "$@" ;;
    upload) cmd_upload "$@" ;;
    import-url) cmd_import_url "$@" ;;
    stats) cmd_stats "$@" ;;
    scrape-test) cmd_scrape_test "$@" ;;
    devices) cmd_devices "$@" ;;
    *)
      echo "error: unknown command '$cmd'" >&2
      usage >&2
      exit 1
      ;;
  esac
}

main "$@"
