#!/usr/bin/env bash
# Shared helpers for the example recipe images. Source it from a recipe script:
#
#   . /usr/local/lib/capi/capi-lib.sh
#
# It implements the recipe side of the controller-to-Job contract (docs/contract.md):
#   - reading CAPI_PARAM_*, CAPI_OUTPUT_* and CAPI_HOST_VAR_* variables
#   - writing the output JSON to the termination message (max 4 KB)
#
# Requires: bash, jq.

CAPI_TERMINATION_LOG="${CAPI_TERMINATION_LOG:-/dev/termination-log}"
CAPI_OUTPUT_MAX_BYTES="${CAPI_OUTPUT_MAX_BYTES:-4096}"

capi_log() {
  printf '%s [%s] %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "${CAPI_STEP_NAME:-recipe}" "$*" >&2
}

capi_die() {
  capi_log "ERROR: $*"
  exit 1
}

# capi_envname KEY: the controller's naming rule for variable suffixes:
# upper-case, every character outside [A-Z0-9_] replaced by '_'.
capi_envname() {
  printf '%s' "$1" | tr '[:lower:]' '[:upper:]' | sed 's/[^A-Z0-9_]/_/g'
}

# capi_lookup PREFIX KEY: value of PREFIX<KEY> in the environment. camelCase keys lose their word
# boundary in the variable name (param kubernetesVersion -> CAPI_PARAM_KUBERNETESVERSION), so when
# PREFIX<SNAKE_KEY> is empty the variant without underscores is tried too: a recipe asking for
# kubernetes_version also finds a param written kubernetesVersion.
capi_lookup() {
  local key var
  key="$(capi_envname "$2")"
  var="$1$key"
  if [ -n "${!var:-}" ]; then
    printf '%s' "${!var}"
    return 0
  fi
  var="$1${key//_/}"
  printf '%s' "${!var:-}"
}

# capi_param NAME [DEFAULT]: value of the merged param NAME (CAPI_PARAM_<NAME>).
capi_param() {
  local v
  v="$(capi_lookup CAPI_PARAM_ "$1")"
  printf '%s' "${v:-${2:-}}"
}

# capi_output STEP KEY: an output of an earlier step (CAPI_OUTPUT_<STEP>_<KEY>).
capi_output() {
  capi_lookup CAPI_OUTPUT_ "$1_$2"
}

# capi_host_var KEY: a JobHost.spec.vars entry (CAPI_HOST_VAR_<KEY>), pool mode only.
capi_host_var() {
  capi_lookup CAPI_HOST_VAR_ "$1"
}

# capi_first A B C...: first non-empty argument.
capi_first() {
  local v
  for v in "$@"; do
    if [ -n "$v" ]; then
      printf '%s' "$v"
      return 0
    fi
  done
  return 0
}

capi_require() {
  local c
  for c in "$@"; do
    command -v "$c" >/dev/null 2>&1 || capi_die "required command not found: $c"
  done
}

# capi_retry ATTEMPTS DELAY_SECONDS CMD...: run CMD until it succeeds.
capi_retry() {
  local attempts="$1" delay="$2" n=1
  shift 2
  until "$@"; do
    if [ "$n" -ge "$attempts" ]; then
      return 1
    fi
    n=$((n + 1))
    sleep "$delay"
  done
}

# capi_build_output [OPTIONS]: print the output JSON (plan section 5, "Output").
#   --address ADDR                 add an InternalIP address
#   --address-type TYPE ADDR       add an address of the given type (InternalIP, ExternalIP, Hostname, ...)
#   --addresses-json JSON          add the addresses of a JSON array of {type,address}
#   --output KEY=VALUE             add an entry to "outputs" (values are strings)
#   --provider-id ID               override the provider ID
#   --failure-domain FD
#   --cpu N --memory 16Gi --disk 80Gi   observed size ("resources")
capi_build_output() {
  local json='{}'
  while [ $# -gt 0 ]; do
    case "$1" in
      --address)
        json="$(jq -c --arg a "$2" '.addresses += [{"type":"InternalIP","address":$a}]' <<<"$json")"; shift 2 ;;
      --address-type)
        json="$(jq -c --arg t "$2" --arg a "$3" '.addresses += [{"type":$t,"address":$a}]' <<<"$json")"; shift 3 ;;
      --addresses-json)
        json="$(jq -c --argjson a "$2" '.addresses += $a' <<<"$json")"; shift 2 ;;
      --output)
        json="$(jq -c --arg k "${2%%=*}" --arg v "${2#*=}" '.outputs[$k] = $v' <<<"$json")"; shift 2 ;;
      --provider-id)
        json="$(jq -c --arg v "$2" '.providerID = $v' <<<"$json")"; shift 2 ;;
      --failure-domain)
        json="$(jq -c --arg v "$2" '.failureDomain = $v' <<<"$json")"; shift 2 ;;
      --cpu)
        json="$(jq -c --arg v "$2" '.resources.cpu = $v' <<<"$json")"; shift 2 ;;
      --memory)
        json="$(jq -c --arg v "$2" '.resources.memory = $v' <<<"$json")"; shift 2 ;;
      --disk)
        json="$(jq -c --arg v "$2" '.resources.disk = $v' <<<"$json")"; shift 2 ;;
      *)
        capi_die "capi_build_output: unknown option $1" ;;
    esac
  done
  printf '%s' "$json"
}

# capi_emit JSON: validate JSON and write it to the termination message.
# Fails when it is not valid JSON or larger than 4 KB: put big data on the state PVC instead.
capi_emit() {
  local json size
  json="$(printf '%s' "$1" | jq -c .)" || capi_die "output is not valid JSON"
  size="$(printf '%s' "$json" | wc -c | tr -d ' ')"
  if [ "$size" -gt "$CAPI_OUTPUT_MAX_BYTES" ]; then
    capi_die "output is $size bytes, the limit is $CAPI_OUTPUT_MAX_BYTES (use /run/capi/state for large data)"
  fi
  printf '%s' "$json" >"$CAPI_TERMINATION_LOG"
  capi_log "output: $json"
}

# capi_state_dir: print /run/capi/state when it is mounted (spec.state set), else nothing.
capi_state_dir() {
  if [ -d /run/capi/state ] && [ -w /run/capi/state ]; then
    printf '%s' /run/capi/state
  fi
}
