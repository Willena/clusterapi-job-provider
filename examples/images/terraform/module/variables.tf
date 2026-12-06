# Contract with the terraform-apply / terraform-destroy recipes: these variables are written to
# terraform.tfvars.json from the CAPI_* environment (see examples/images/terraform/bin/capi-terraform-common).
variable "machine_name" { type = string }
variable "machine_uid" { type = string } # idempotency key, store it on the VM (custom field / tag)
variable "cluster_name" { type = string }
variable "role" { type = string }
variable "failure_domain" {
  type    = string
  default = ""
}
variable "flavor" {
  type    = string
  default = ""
}
variable "cpu" {
  type    = string
  default = ""
}
variable "memory_mib" {
  type    = string
  default = ""
}
variable "disk_gib" {
  type    = string
  default = ""
}
variable "extra_disks_json" {
  type    = string
  default = "[]"
}

# Free-form, from the tf_vars_json param.
variable "group" {
  type    = string
  default = ""
}
variable "environment" {
  type    = string
  default = ""
}
variable "blueprint" {
  type    = string
  default = ""
}
