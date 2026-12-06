# host-power-on and host-power-off recipes (Redfish and IPMI power control of a pool host).
# Build context is examples/:
#   docker build -f examples/images/host-power/Dockerfile -t <registry>/host-power:dev examples
FROM alpine:3.21
RUN apk add --no-cache bash curl jq coreutils ca-certificates ipmitool
COPY images/lib/capi-lib.sh /usr/local/lib/capi/
COPY images/host-power/bin/ /usr/local/bin/
RUN chmod +x /usr/local/bin/host-power
# The JobTemplates set `command`; no default entrypoint on purpose.
