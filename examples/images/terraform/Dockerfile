# terraform-apply and terraform-destroy recipes (Terraform-based CloudBolt variant).
# Build context is examples/:
#   docker build -f examples/images/terraform/Dockerfile -t <registry>/terraform:dev examples
#
# Air-gapped installs: bake the providers into the image (terraform providers mirror) and set
# TF_CLI_ARGS_init=-plugin-dir=/opt/capi/terraform-providers in the JobTemplate env.
FROM hashicorp/terraform:1.17
RUN apk add --no-cache bash curl jq coreutils ca-certificates
COPY images/lib/capi-lib.sh images/lib/cb-lib.sh /usr/local/lib/capi/
COPY images/terraform/bin/ /usr/local/bin/
COPY images/terraform/module/ /opt/capi/terraform/module/
RUN chmod +x /usr/local/bin/terraform-apply /usr/local/bin/terraform-destroy
ENTRYPOINT []
