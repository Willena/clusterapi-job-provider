#!/usr/bin/env bash
# CloudBolt REST API helpers shared by the cloudbolt-* and terraform-* recipes.
# Source after capi-lib.sh:   . /usr/local/lib/capi/capi-lib.sh; . /usr/local/lib/capi/cb-lib.sh
#
# REFERENCE IMPLEMENTATION. The endpoint paths and JSON field names follow the CloudBolt v2 REST API
# as documented for recent releases, but CloudBolt installations differ (blueprints, build items,
# parameter names, approval workflows). Everything environment-specific is a param (see the JobTemplates)
# so that you can adapt it without touching this file. Verify against your CloudBolt before use.
#
# Credentials (from a Secret, see examples/jobtemplates/cloudbolt-order.yaml):
#   CB_URL            e.g. https://cloudbolt.example.com
#   CB_USERNAME, CB_PASSWORD      or      CB_TOKEN
#   CB_INSECURE=true  to skip TLS verification (not recommended)
#
# The machine UID (CAPI_MACHINE_UID) is the idempotency key. It is sent to CloudBolt as an order
# parameter (default name: capi_machine_uid, a custom field you must create) and found again by
# looking for the UID anywhere in the server (or order) JSON. Lookups against CloudBolt are the
# source of truth. The state PVC, when present, is only a shortcut.

CB_POLL_INTERVAL="${CB_POLL_INTERVAL:-15}"

cb_login() {
  : "${CB_URL:?CB_URL is required}"
  CB_URL="${CB_URL%/}"
  if [ -z "${CB_TOKEN:-}" ]; then
    : "${CB_USERNAME:?CB_USERNAME is required when CB_TOKEN is not set}"
    : "${CB_PASSWORD:?CB_PASSWORD is required when CB_TOKEN is not set}"
    local body resp
    body="$(jq -nc --arg u "$CB_USERNAME" --arg p "$CB_PASSWORD" '{username:$u,password:$p}')"
    resp="$(CB_NO_AUTH=true cb_api POST /api/v2/api-token-auth/ "$body")" || capi_die "CloudBolt login failed"
    CB_TOKEN="$(jq -r '.token // empty' <<<"$resp")"
    [ -n "$CB_TOKEN" ] || capi_die "CloudBolt login returned no token"
  fi
}

# cb_api METHOD PATH_OR_URL [JSON_BODY]: prints the response body. GET requests are retried,
# anything else is sent once (a lost response must not create a second order).
cb_api() {
  local method="$1" path="$2" data="${3:-}" url attempts=1 n=1 out
  case "$path" in
    http*) url="$path" ;;
    *) url="${CB_URL}${path}" ;;
  esac
  [ "$method" = GET ] && attempts=3
  local args=(-sS --fail-with-body --max-time "${CB_HTTP_TIMEOUT:-60}" -X "$method" -H "Accept: application/json")
  [ "${CB_NO_AUTH:-}" = true ] || args+=(-H "Authorization: Bearer ${CB_TOKEN}")
  [ "${CB_INSECURE:-false}" = true ] && args+=(-k)
  [ -n "$data" ] && args+=(-H "Content-Type: application/json" --data "$data")
  while true; do
    if out="$(curl "${args[@]}" "$url" 2>&1)"; then
      printf '%s' "$out"
      return 0
    fi
    if [ "$n" -ge "$attempts" ]; then
      capi_log "CloudBolt API $method $path failed: ${out:0:500}"
      return 1
    fi
    n=$((n + 1))
    sleep 5
  done
}

# cb_ref TYPE VALUE: a CloudBolt resource reference. Accepts an id (GRP-123) or a path (/api/v2/groups/GRP-123/).
cb_ref() {
  case "$2" in
    /*) printf '%s' "$2" ;;
    *) printf '/api/v2/%s/%s/' "$1" "$2" ;;
  esac
}

# cb_group: the CloudBolt group (param group, or cloudboltGroup as set by the example cluster templates).
cb_group() {
  capi_first "$(capi_param group)" "$(capi_param cloudbolt_group)"
}

cb_hostname() {
  capi_param hostname "${CAPI_MACHINE_NAME:?}"
}

# cb_find_server: print the (detailed) server JSON of this machine and return 0; return 1 when there is
# none and 2 when the API failed. Decommissioned servers (status HISTORICAL) are ignored.
# uid_match=strict (default): the machine UID must appear in the server JSON.
# uid_match=hostname: a server with the exact hostname is accepted (only safe when hostnames are unique).
cb_find_server() {
  local host resp candidates href detail mode
  host="$(cb_hostname)"
  mode="$(capi_param uid_match strict)"
  resp="$(cb_api GET "/api/v2/servers/?$(capi_param server_filter 'filter=hostname:')${host}")" || return 2
  candidates="$(jq -r --arg h "$host" '[(._embedded.servers // [])[] | select(.hostname == $h and .status != "HISTORICAL")] | .[]._links.self.href' <<<"$resp")"
  for href in $candidates; do
    detail="$(cb_api GET "$href")" || return 2
    if [ "$mode" = hostname ] || jq -e --arg uid "$CAPI_MACHINE_UID" 'tostring | contains($uid)' <<<"$detail" >/dev/null; then
      printf '%s' "$detail"
      return 0
    fi
  done
  return 1
}

# cb_server_by_id ID: print the server JSON, return 1 if it does not exist or is HISTORICAL.
cb_server_by_id() {
  local detail
  detail="$(cb_api GET "/api/v2/servers/$1/" 2>/dev/null)" || return 1
  jq -e '.status != "HISTORICAL"' <<<"$detail" >/dev/null || return 1
  printf '%s' "$detail"
}

cb_order_id() { # extract an order id from an order JSON
  jq -r '.id // (._links.self.href // "" | capture("(?<id>ORD-[0-9]+)").id) // empty' <<<"$1"
}

# cb_find_inflight_order: print the id of an ACTIVE or PENDING order carrying this machine's UID.
# Order lookups are best effort: the order JSON must expose the parameters for the UID to be found.
cb_find_inflight_order() {
  local status resp hrefs href detail state sid
  state="$(capi_state_dir)"
  if [ -n "$state" ] && [ -s "$state/cloudbolt-order-id" ]; then
    sid="$(cat "$state/cloudbolt-order-id")"
    if detail="$(cb_api GET "/api/v2/orders/$sid/" 2>/dev/null)" &&
       jq -e '(.status // "" | ascii_downcase) as $s | ($s == "active" or $s == "pending")' <<<"$detail" >/dev/null; then
      printf '%s' "$sid"
      return 0
    fi
  fi
  for status in ACTIVE PENDING; do
    resp="$(cb_api GET "/api/v2/orders/?filter=status:${status}" 2>/dev/null)" || continue
    hrefs="$(jq -r '(._embedded.orders // [])[]._links.self.href' <<<"$resp")"
    for href in $hrefs; do
      detail="$(cb_api GET "$href" 2>/dev/null)" || continue
      if jq -e --arg uid "$CAPI_MACHINE_UID" 'tostring | contains($uid)' <<<"$detail" >/dev/null; then
        cb_order_id "$detail"
        return 0
      fi
    done
  done
  return 1
}

# cb_wait_order ORDER_ID: poll until the order is finished. Returns 0 on success.
# Terminal failure states (FAILURE, CANCELED, DENIED, WARNING) return 1. poll_timeout_seconds bounds the wait and
# must be lower than the step timeout, so that the recipe can report a clear error.
cb_wait_order() {
  local id="$1" deadline status detail
  deadline=$(( $(date +%s) + $(capi_param poll_timeout_seconds 2400) ))
  while true; do
    detail="$(cb_api GET "/api/v2/orders/$id/")" || return 1
    status="$(jq -r '(.status // "") | ascii_downcase' <<<"$detail")"
    case "$status" in
      success) capi_log "order $id succeeded"; return 0 ;;
      failure|canceled|cancelled|denied|warning) capi_log "order $id ended with status $status"; return 1 ;;
    esac
    if [ "$(date +%s)" -ge "$deadline" ]; then
      capi_log "order $id still '$status' after the poll timeout"
      return 1
    fi
    capi_log "order $id status: ${status:-unknown}"
    sleep "$CB_POLL_INTERVAL"
  done
}

# cb_order_json: build the order body from the CAPI_* variables. All names are params with defaults.
cb_order_json() {
  local params flavor_params group blueprint env item mem_unit mem memval
  params="$(jq -nc --arg k "$(capi_param param_hostname hostname)" --arg v "$(cb_hostname)" '{($k):$v}')"
  params="$(jq -c --arg k "$(capi_param param_uid capi_machine_uid)" --arg v "$CAPI_MACHINE_UID" '. + {($k):$v}' <<<"$params")"

  # Precedence: flavor map < explicit resources < extra_parameters.
  if [ -n "${CAPI_FLAVOR:-}" ]; then
    if [ -n "$(capi_param param_flavor)" ]; then
      params="$(jq -c --arg k "$(capi_param param_flavor)" --arg v "$CAPI_FLAVOR" '. + {($k):$v}' <<<"$params")"
    fi
    if [ -n "$(capi_param flavor_map_json)" ]; then
      flavor_params="$(jq -c --arg f "$CAPI_FLAVOR" '.[$f] // {}' <<<"$(capi_param flavor_map_json)")"
      params="$(jq -c --argjson p "$flavor_params" '. + $p' <<<"$params")"
    fi
  fi
  if [ -n "${CAPI_RESOURCES_CPU:-}" ]; then
    params="$(jq -c --arg k "$(capi_param param_cpu cpu-cnt)" --arg v "$CAPI_RESOURCES_CPU" '. + {($k):$v}' <<<"$params")"
  fi
  if [ -n "${CAPI_RESOURCES_MEMORY_MIB:-}" ]; then
    mem_unit="$(capi_param memory_unit GB)"
    if [ "$mem_unit" = MB ]; then
      memval="$CAPI_RESOURCES_MEMORY_MIB"
    else
      memval=$(( (CAPI_RESOURCES_MEMORY_MIB + 1023) / 1024 ))
    fi
    params="$(jq -c --arg k "$(capi_param param_memory mem-size)" --arg v "$memval" '. + {($k):$v}' <<<"$params")"
  fi
  if [ -n "${CAPI_RESOURCES_DISK_GIB:-}" ]; then
    params="$(jq -c --arg k "$(capi_param param_disk disk-size)" --arg v "$CAPI_RESOURCES_DISK_GIB" '. + {($k):$v}' <<<"$params")"
  fi
  if [ -n "${CAPI_RESOURCES_EXTRA_DISKS:-}" ] && [ -n "$(capi_param param_extra_disks)" ]; then
    params="$(jq -c --arg k "$(capi_param param_extra_disks)" --arg v "$CAPI_RESOURCES_EXTRA_DISKS" '. + {($k):$v}' <<<"$params")"
  fi
  if [ -n "$(capi_param userdata_param)" ] && [ -r /run/capi/bootstrap/value ]; then
    params="$(jq -c --arg k "$(capi_param userdata_param)" --rawfile v /run/capi/bootstrap/value '. + {($k):($v|@base64)}' <<<"$params")"
  fi
  if [ -n "$(capi_param extra_parameters)" ]; then
    params="$(jq -c --argjson p "$(capi_param extra_parameters)" '. + $p' <<<"$params")"
  fi

  group="$(cb_group)"; blueprint="$(capi_param blueprint)"; env="$(capi_param environment)"
  item="$(capi_param build_item build)"
  [ -n "$group" ] && [ -n "$blueprint" ] && [ -n "$env" ] ||
    capi_die "params group, blueprint and environment are required"
  jq -nc \
    --arg group "$(cb_ref groups "$group")" --arg bp "$(cb_ref blueprints "$blueprint")" \
    --arg env "$(cb_ref environments "$env")" --arg item "$item" --argjson params "$params" '
    {group: $group, "submit-now": "true",
     items: {"deploy-items": [{blueprint: $bp,
       "blueprint-items-arguments": {($item): {environment: $env, parameters: $params}}}]}}'
}

# cb_decommission_server SERVER_JSON: submit a decommission order for the server and wait for it.
cb_decommission_server() {
  local server="$1" href env group body resp oid
  href="$(jq -r '._links.self.href' <<<"$server")"
  env="$(jq -r '._links.environment.href // empty' <<<"$server")"
  group="$(cb_group)"
  if [ -n "$group" ]; then group="$(cb_ref groups "$group")"; else group="$(jq -r '._links.group.href // empty' <<<"$server")"; fi
  body="$(jq -nc --arg g "$group" --arg e "$env" --arg s "$href" \
    '{group:$g, "submit-now":"true", items:{"decom-items":[{environment:$e, servers:[$s]}]}}')"
  resp="$(cb_api POST /api/v2/orders/ "$body")" || return 1
  oid="$(cb_order_id "$resp")"
  [ -n "$oid" ] || { capi_log "decommission order has no id: $resp"; return 1; }
  capi_log "decommission order $oid submitted for $href"
  cb_wait_order "$oid"
}
