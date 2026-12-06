# ansible-configure and ansible-reset recipes, based on the ansible-runner image.
# Build context is examples/:
#   docker build -f examples/images/ansible-configure/Dockerfile -t <registry>/ansible-configure:dev examples
FROM quay.io/ansible/ansible-runner:latest
USER root
RUN dnf -y install jq openssh-clients sshpass python3-pyyaml \
 && dnf clean all
COPY images/lib/capi-lib.sh images/lib/cloud-config-to-sh.py /usr/local/lib/capi/
COPY images/ansible-configure/bin/ /usr/local/bin/
COPY ansible/ /opt/capi/ansible/
RUN chmod +x /usr/local/bin/ansible-configure /usr/local/bin/ansible-reset /usr/local/lib/capi/cloud-config-to-sh.py
# The JobTemplates set `command`; no default entrypoint on purpose.
ENTRYPOINT []
