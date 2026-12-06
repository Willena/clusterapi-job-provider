# SKELETON of a CloudBolt VM module, to be adapted to your CloudBolt Terraform provider version.
# It is not meant to apply as is: the resource type and attributes below are placeholders showing
# where the CAPI_* contract plugs in. Replace the provider and resource with the ones you use
# (see the CloudBolt Terraform provider documentation) and keep the contract:
#
#   inputs  : variables.tf (machine_name, machine_uid, cpu, memory_mib, disk_gib, flavor, ...)
#   outputs : outputs.tf   (address, vm_id, optional order_id)
#
# Idempotency: machine_uid MUST be stored on the VM (custom field or tag). The recipe looks the VM
# up by UID in CloudBolt when the state is lost (plan section 6), then imports it into
# `cloudbolt_vm.this` (param tf_import_address).
terraform {
  required_providers {
    cloudbolt = {
      source = "CloudBoltSoftware/cloudbolt" # adapt
    }
  }
}

# Credentials come from the environment (CB_URL, CB_USERNAME, CB_PASSWORD), mapped by the JobTemplate to the
# provider's own variables if they differ.
provider "cloudbolt" {}

resource "cloudbolt_vm" "this" { # placeholder resource type
  hostname    = var.machine_name
  group       = var.group
  environment = var.environment
  blueprint   = var.blueprint

  cpu_cnt   = var.cpu == "" ? null : tonumber(var.cpu)
  mem_size  = var.memory_mib == "" ? null : ceil(tonumber(var.memory_mib) / 1024)
  disk_size = var.disk_gib == "" ? null : tonumber(var.disk_gib)

  parameters = {
    capi_machine_uid = var.machine_uid
    capi_cluster     = var.cluster_name
    capi_role        = var.role
    flavor           = var.flavor
  }
}
