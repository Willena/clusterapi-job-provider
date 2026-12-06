#!/usr/bin/env bash
# Smoke test of the shell recipes against a fake CloudBolt (no Docker, no cluster needed).
# Needs: bash, jq, curl, python3 with PyYAML.   Usage: examples/images/selftest/selftest.sh
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
lib="$here/../lib"; export CAPI_LIB_DIR="$lib"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

# 1. capi-lib
(
  # shellcheck source=/dev/null
  . "$lib/capi-lib.sh"
  export CAPI_PARAM_SSH_USER=bob CAPI_OUTPUT_ORDER_VM_VMID=SVR-9 CAPI_HOST_VAR_SSH_USER=alice
  [ "$(capi_envname 'order-vm_vmId')" = ORDER_VM_VMID ] || fail envname
  [ "$(capi_param ssh_user)" = bob ] || fail param
  [ "$(capi_output order-vm vmId)" = SVR-9 ] || fail output
  [ "$(capi_host_var ssh_user)" = alice ] || fail hostvar
  CAPI_PARAM_KUBERNETESVERSION=1.31.4 bash -c ". '$lib/capi-lib.sh'; [ \"\$(capi_param kubernetes_version)\" = 1.31.4 ]" || fail "camelCase param fallback"
  CAPI_TERMINATION_LOG="$tmp/term" capi_emit "$(capi_build_output --address 1.2.3.4 --output a=b --cpu 4)" 2>/dev/null
  jq -e '.addresses[0].address == "1.2.3.4" and .outputs.a == "b" and .resources.cpu == "4"' "$tmp/term" >/dev/null || fail output-json
  big="{\"outputs\":{\"k\":\"$(head -c 5000 /dev/zero | tr '\0' x)\"}}"
  if (CAPI_TERMINATION_LOG="$tmp/big" capi_emit "$big") 2>/dev/null; then fail "4KB limit not enforced"; fi
)

# 2. cloud-config converter
python3 "$lib/cloud-config-to-sh.py" --state-dir "$tmp/state" - >"$tmp/boot.sh" 2>/dev/null <<YAML
#cloudconfig
write_files:
- path: $tmp/x/hello.txt
  permissions: '0600'
  content: hi
runcmd:
- echo ran >> $tmp/x/ran
- ["true"]
YAML
bash "$tmp/boot.sh" >/dev/null || fail "converted script failed"
second="$(bash "$tmp/boot.sh")"
case "$second" in *skip*) ;; *) fail "converted script is not resumable" ;; esac
[ "$(cat "$tmp/x/hello.txt")" = hi ] && [ "$(wc -l <"$tmp/x/ran" | tr -d ' ')" = 1 ] || fail "converted script ran an action twice"

# 3. cloudbolt recipes against the mock
# curl is replaced by a shim that talks to the in-process mock (the sandbox may forbid local sockets).
mkdir -p "$tmp/bin"
cp "$here/fake-curl" "$tmp/bin/curl"
cp "$here/mock-cloudbolt.py" "$tmp/bin/mock-cloudbolt.py"
export PATH="$tmp/bin:$PATH" MOCK_STATE="$tmp/mock-state.json"
mock_log="$MOCK_STATE.log"
export CB_URL="http://cloudbolt.invalid" CB_USERNAME=u CB_PASSWORD=p CB_POLL_INTERVAL=0 CB_INSECURE=false
export CAPI_MACHINE_NAME=m-1 CAPI_MACHINE_UID=11111111-2222-3333-4444-555555555555 CAPI_CLUSTER_NAME=c CAPI_ROLE=worker
export CAPI_FLAVOR=medium CAPI_RESOURCES_CPU=4 CAPI_RESOURCES_MEMORY_MIB=16384 CAPI_RESOURCES_DISK_GIB=80
export CAPI_PARAM_GROUP=GRP-1 CAPI_PARAM_BLUEPRINT=BP-1 CAPI_PARAM_ENVIRONMENT=ENV-1
export CAPI_PARAM_FLAVOR_MAP_JSON='{"medium":{"os":"ubuntu"}}'
export CAPI_TERMINATION_LOG="$tmp/out1"
"$here/../cloudbolt/bin/cloudbolt-order" 2>"$tmp/o1.log" || { cat "$tmp/o1.log" "$mock_log"; fail "order failed"; }
jq -e '.addresses[0].address == "10.1.2.1" and .outputs.vmId == "SVR-1" and .resources.cpu == "4" and .resources.memory == "16Gi"' "$tmp/out1" >/dev/null || fail "order output: $(cat "$tmp/out1")"
grep -q '"mem-size": "16"' "$mock_log" || fail "memory not mapped to GB"
grep -q '"os": "ubuntu"' "$mock_log" || fail "flavor map not applied"

# Idempotent: a second run must not place a second order.
export CAPI_TERMINATION_LOG="$tmp/out2"
"$here/../cloudbolt/bin/cloudbolt-order" 2>"$tmp/o2.log" || { cat "$tmp/o2.log"; fail "second order run failed"; }
[ "$(grep -c '^ORDER' "$mock_log")" = 1 ] || fail "second run ordered again"
# orderId is only known to the run that placed the order
[ "$(jq -c "del(.outputs.orderId)" "$tmp/out1")" = "$(jq -c . "$tmp/out2")" ] || fail "outputs differ between runs"

# Decommission, then again (idempotent), then for a machine that never existed.
export CAPI_OUTPUT_ORDER_VM_VMID=SVR-1 CAPI_TERMINATION_LOG="$tmp/out3"
"$here/../cloudbolt/bin/cloudbolt-decommission" 2>"$tmp/d1.log" || { cat "$tmp/d1.log"; fail "decommission failed"; }
"$here/../cloudbolt/bin/cloudbolt-decommission" 2>"$tmp/d2.log" || { cat "$tmp/d2.log"; fail "second decommission failed"; }
CAPI_MACHINE_UID=other CAPI_MACHINE_NAME=other CAPI_OUTPUT_ORDER_VM_VMID= "$here/../cloudbolt/bin/cloudbolt-decommission" 2>/dev/null || fail "decommission of an unknown machine must succeed"
# 4. host-power (Redfish and IPMI) against BMC shims
bmc="$tmp/bmc"; mkdir -p "$bmc/bin" "$bmc/creds"
cp "$here/fake-redfish-curl" "$bmc/bin/curl"; cp "$here/fake-ipmitool" "$bmc/bin/ipmitool"
printf 'admin' >"$bmc/creds/bmc-username"; printf 's3"cret' >"$bmc/creds/bmc-password"
power="$here/../host-power/bin/host-power"
unset CAPI_FLAVOR CAPI_RESOURCES_CPU CAPI_RESOURCES_MEMORY_MIB CAPI_RESOURCES_DISK_GIB CAPI_PARAM_GROUP CAPI_PARAM_BLUEPRINT CAPI_PARAM_ENVIRONMENT CAPI_PARAM_FLAVOR_MAP_JSON
export CAPI_HOST_CREDENTIALS_DIR="$bmc/creds" CAPI_HOST_VAR_BMC_ADDRESS=10.0.1.21 CAPI_HOST_ADDRESS=127.0.0.1
export POWER_POLL_INTERVAL=0 FAKE_BMC_STATE="$bmc/state" CAPI_PARAM_BOOT_WAIT_SECONDS=0 CAPI_PARAM_GRACEFUL_TIMEOUT_SECONDS=1
power_run() { # ACTION: run host-power with the shims in front of PATH
  PATH="$bmc/bin:$PATH" CAPI_TERMINATION_LOG="$bmc/out" "$power" "$1" 2>"$bmc/err.log" || { cat "$bmc/err.log"; fail "host-power $1 ($CAPI_PARAM_BACKEND) failed"; }
}
for backend in redfish ipmi; do
  export CAPI_PARAM_BACKEND=$backend
  if [ "$backend" = redfish ]; then off=Off on=On; else off=off on=on; fi

  echo "$off" >"$bmc/state"; : >"$bmc/state.log"
  power_run on
  [ "$(cat "$bmc/state")" = "$on" ] || fail "$backend: host not powered on"
  jq -e --arg b "$backend" '.outputs.power == "on" and .outputs.backend == $b' "$bmc/out" >/dev/null || fail "$backend: power-on output: $(cat "$bmc/out")"
  # Idempotent: already on, no second power request.
  : >"$bmc/state.log"; power_run on
  if grep -Eq 'POST|power on' "$bmc/state.log"; then fail "$backend: power on again when already on"; fi

  power_run off
  [ "$(cat "$bmc/state")" = "$off" ] || fail "$backend: host not powered off"
  grep -Eq 'GracefulShutdown|power soft' "$bmc/state.log" || fail "$backend: no graceful shutdown requested"
  if grep -Eq 'ForceOff|power off' "$bmc/state.log"; then fail "$backend: forced off although the shutdown worked"; fi
  : >"$bmc/state.log"; power_run off
  if grep -Eq 'POST|power (soft|off|on)' "$bmc/state.log"; then fail "$backend: power request when already off"; fi

  # The OS ignores the shutdown: the power is cut after graceful_timeout_seconds.
  echo "$on" >"$bmc/state"; : >"$bmc/state.log"
  FAKE_BMC_IGNORE_GRACEFUL=1 power_run off
  [ "$(cat "$bmc/state")" = "$off" ] || fail "$backend: host not forced off"
  grep -Eq 'ForceOff|power off' "$bmc/state.log" || fail "$backend: power not cut after the graceful timeout"
done
# A host that never boots must fail the power-on step (nothing listens on port 1).
export CAPI_PARAM_BACKEND=redfish; echo Off >"$bmc/state"
if PATH="$bmc/bin:$PATH" CAPI_PARAM_BOOT_WAIT_SECONDS=1 CAPI_PARAM_SSH_PORT=1 CAPI_TERMINATION_LOG="$bmc/out" "$power" on 2>/dev/null; then fail "power-on must fail when the host never boots"; fi
# No BMC address: clear error, no crash.
if (unset CAPI_HOST_VAR_BMC_ADDRESS; PATH="$bmc/bin:$PATH" "$power" on 2>"$bmc/err.log"); then fail "power-on without bmc_address must fail"; fi
grep -q bmc_address "$bmc/err.log" || fail "missing bmc_address is not explained"
echo "selftest OK"
