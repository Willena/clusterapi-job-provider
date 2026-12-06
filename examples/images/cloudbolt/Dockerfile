# CloudBolt REST API recipes (cloudbolt-order, cloudbolt-decommission).
# Build context is examples/:
#   docker build -f examples/images/cloudbolt/Dockerfile -t <registry>/cloudbolt:dev examples
FROM alpine:3.21
RUN apk add --no-cache bash curl jq coreutils ca-certificates
COPY images/lib/capi-lib.sh images/lib/cb-lib.sh /usr/local/lib/capi/
COPY images/cloudbolt/bin/ /usr/local/bin/
RUN chmod +x /usr/local/bin/cloudbolt-order /usr/local/bin/cloudbolt-decommission
# The JobTemplates set `command`; no default entrypoint on purpose.
