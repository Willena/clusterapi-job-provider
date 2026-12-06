# fake-infra recipes (fake-infra-order, fake-infra-delete): provision a kind node with the Docker socket. CI only.
# Build context is examples/:
#   docker build -f examples/images/fake-infra/Dockerfile -t <registry>/fake-infra:dev examples
FROM docker:27-cli
RUN apk add --no-cache bash jq python3 py3-yaml coreutils
COPY images/lib/capi-lib.sh images/lib/cloud-config-to-sh.py /usr/local/lib/capi/
COPY images/fake-infra/bin/ /usr/local/bin/
RUN chmod +x /usr/local/bin/fake-infra-order /usr/local/bin/fake-infra-delete /usr/local/lib/capi/cloud-config-to-sh.py
ENTRYPOINT []
