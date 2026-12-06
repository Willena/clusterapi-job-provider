// Package webhooks implements the admission webhooks of the provider:
// spec validation for every kind, and immutability of templates
// (SSA dry-run aware for the CAPI topology controller).
package webhooks

import (
	ctrl "sigs.k8s.io/controller-runtime"

	infrav1 "github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// SetupWithManager registers the validating webhooks on the manager's webhook server.
func SetupWithManager(mgr ctrl.Manager) error {
	if err := ctrl.NewWebhookManagedBy(mgr, &infrav1.JobMachine{}).WithValidator(&JobMachineWebhook{}).Complete(); err != nil {
		return err
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &infrav1.JobMachineTemplate{}).WithValidator(&JobMachineTemplateWebhook{}).Complete(); err != nil {
		return err
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &infrav1.JobCluster{}).WithValidator(&JobClusterWebhook{}).Complete(); err != nil {
		return err
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &infrav1.JobClusterTemplate{}).WithValidator(&JobClusterTemplateWebhook{}).Complete(); err != nil {
		return err
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &infrav1.JobTemplate{}).WithValidator(&JobTemplateWebhook{}).Complete(); err != nil {
		return err
	}
	return ctrl.NewWebhookManagedBy(mgr, &infrav1.JobHost{}).WithValidator(&JobHostWebhook{}).Complete()
}
