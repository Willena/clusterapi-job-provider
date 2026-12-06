package engine

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// Volume names and mount paths of the Job contract (plan section 5).
const (
	BootstrapVolumeName = "capi-bootstrap"
	BootstrapMountPath  = "/run/capi/bootstrap"

	HostCredentialsVolumeName = "capi-host-credentials"
	HostCredentialsMountPath  = "/run/capi/host-credentials"

	StateVolumeName = "capi-state"
	StateMountPath  = "/run/capi/state"
)

const (
	mib = int64(1) << 20
	gib = int64(1) << 30
)

// EnvVarName returns prefix followed by key, upper-cased, with every character outside [A-Z0-9_] replaced by '_'.
// The prefix is used as is.
func EnvVarName(prefix, key string) string {
	var b strings.Builder
	b.WriteString(prefix)
	for _, c := range strings.ToUpper(key) {
		if (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			b.WriteRune(c)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// envList is an ordered list of env vars where a later set of the same name replaces the earlier value.
type envList struct {
	vars  []corev1.EnvVar
	index map[string]int
}

func (l *envList) set(name, value string) {
	// Kubernetes expands $(VAR) references in env values; "$$" is the escape of "$", so values reach the
	// container verbatim.
	value = strings.ReplaceAll(value, "$", "$$")
	if l.index == nil {
		l.index = map[string]int{}
	}
	if i, ok := l.index[name]; ok {
		l.vars[i].Value = value
		return
	}
	l.index[name] = len(l.vars)
	l.vars = append(l.vars, corev1.EnvVar{Name: name, Value: value})
}

func (l *envList) setIfNotEmpty(name, value string) {
	if value != "" {
		l.set(name, value)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ceilDiv returns ceil(n/d) for positive d.
func ceilDiv(n, d int64) int64 {
	if n <= 0 {
		return 0
	}
	return (n + d - 1) / d
}

// quantityCeil returns q in units of unit, rounded up.
func quantityCeil(q resource.Quantity, unit int64) int64 {
	return ceilDiv(q.Value(), unit)
}

type extraDiskEnv struct {
	Name    string            `json:"name"`
	SizeGiB int64             `json:"sizeGiB"`
	Params  map[string]string `json:"params"`
}

type hostAddressEnv struct {
	Type    clusterv1.MachineAddressType `json:"type"`
	Address string                       `json:"address"`
}

// buildEnv returns the CAPI_* variables of a step in a stable order.
func buildEnv(req Request, step v1alpha1.Step, params map[string]string) []corev1.EnvVar {
	var l envList
	id := req.Identity
	l.setIfNotEmpty("CAPI_CLUSTER_NAME", id.ClusterName)
	l.setIfNotEmpty("CAPI_MACHINE_NAME", id.MachineName)
	l.setIfNotEmpty("CAPI_NAMESPACE", id.Namespace)
	l.setIfNotEmpty("CAPI_MACHINE_UID", id.MachineUID)
	l.setIfNotEmpty("CAPI_ROLE", id.Role)
	l.setIfNotEmpty("CAPI_PROVIDER_ID", id.ProviderID)
	l.setIfNotEmpty("CAPI_FAILURE_DOMAIN", id.FailureDomain)

	l.setIfNotEmpty("CAPI_FLAVOR", req.Sizing.Flavor)
	if res := req.Sizing.Resources; res != nil {
		if res.CPU != nil {
			l.set("CAPI_RESOURCES_CPU", strconv.FormatInt(res.CPU.Value(), 10))
		}
		if res.Memory != nil {
			l.set("CAPI_RESOURCES_MEMORY_MIB", strconv.FormatInt(quantityCeil(*res.Memory, mib), 10))
		}
		if res.Disk != nil {
			l.set("CAPI_RESOURCES_DISK_GIB", strconv.FormatInt(quantityCeil(*res.Disk, gib), 10))
		}
		if len(res.ExtraDisks) > 0 {
			disks := make([]extraDiskEnv, 0, len(res.ExtraDisks))
			for _, d := range res.ExtraDisks {
				p := d.Params
				if p == nil {
					p = map[string]string{}
				}
				disks = append(disks, extraDiskEnv{Name: d.Name, SizeGiB: quantityCeil(d.Size, gib), Params: p})
			}
			if b, err := json.Marshal(disks); err == nil {
				l.set("CAPI_RESOURCES_EXTRA_DISKS", string(b))
			}
		}
	}

	l.setIfNotEmpty("CAPI_NODE_LABELS", v1alpha1.FormatNodeLabels(req.NodeLabels))
	l.setIfNotEmpty("CAPI_NODE_TAINTS", v1alpha1.FormatNodeTaints(req.NodeTaints))

	if h := req.Host; h != nil {
		l.set("CAPI_HOST_NAME", h.Name)
		if addr := primaryAddress(h.Spec.Addresses); addr != "" {
			l.set("CAPI_HOST_ADDRESS", addr)
		}
		if len(h.Spec.Addresses) > 0 {
			addrs := make([]hostAddressEnv, 0, len(h.Spec.Addresses))
			for _, a := range h.Spec.Addresses {
				addrs = append(addrs, hostAddressEnv{Type: a.Type, Address: a.Address})
			}
			if b, err := json.Marshal(addrs); err == nil {
				l.set("CAPI_HOST_ADDRESSES", string(b))
			}
		}
		for _, k := range sortedKeys(h.Spec.Vars) {
			l.set(EnvVarName("CAPI_HOST_VAR_", k), h.Spec.Vars[k])
		}
	}

	for _, k := range sortedKeys(params) {
		l.set(EnvVarName("CAPI_PARAM_", k), params[k])
	}

	for _, s := range sortedKeys(req.Outputs) {
		for _, k := range sortedKeys(req.Outputs[s]) {
			l.set(EnvVarName("CAPI_OUTPUT_", s+"_"+k), req.Outputs[s][k])
		}
	}
	return l.vars
}

// primaryAddress returns the first InternalIP, else the first address.
func primaryAddress(addrs []clusterv1.MachineAddress) string {
	for _, a := range addrs {
		if a.Type == clusterv1.MachineInternalIP {
			return a.Address
		}
	}
	if len(addrs) > 0 {
		return addrs[0].Address
	}
	return ""
}

// injectEnvAndVolumes adds the contract env vars, volumes and mounts to every container and initContainer.
// The env vars come before the ones of the template so that these can reference them with $(VAR).
func injectEnvAndVolumes(pod *corev1.PodSpec, req Request, step v1alpha1.Step, params map[string]string) {
	env := buildEnv(req, step, params)

	var volumes []corev1.Volume
	var mounts []corev1.VolumeMount
	if req.BootstrapSecretName != "" {
		volumes = append(volumes, corev1.Volume{
			Name:         BootstrapVolumeName,
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: req.BootstrapSecretName}},
		})
		mounts = append(mounts, corev1.VolumeMount{Name: BootstrapVolumeName, MountPath: BootstrapMountPath, ReadOnly: true})
	}
	if req.Host != nil && req.Host.Spec.CredentialsRef != nil && req.Host.Spec.CredentialsRef.Name != "" {
		volumes = append(volumes, corev1.Volume{
			Name:         HostCredentialsVolumeName,
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: req.Host.Spec.CredentialsRef.Name}},
		})
		mounts = append(mounts, corev1.VolumeMount{Name: HostCredentialsVolumeName, MountPath: HostCredentialsMountPath, ReadOnly: true})
	}
	if req.StatePVCName != "" {
		volumes = append(volumes, corev1.Volume{
			Name:         StateVolumeName,
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: req.StatePVCName}},
		})
		mounts = append(mounts, corev1.VolumeMount{Name: StateVolumeName, MountPath: StateMountPath})
	}

	// Reserved volume names win over a volume of the template with the same name.
	reserved := map[string]bool{}
	for _, v := range volumes {
		reserved[v.Name] = true
	}
	kept := pod.Volumes[:0:0]
	for _, v := range pod.Volumes {
		if !reserved[v.Name] {
			kept = append(kept, v)
		}
	}
	pod.Volumes = append(kept, volumes...)

	inject := func(c *corev1.Container) {
		own := make([]corev1.EnvVar, 0, len(env)+len(c.Env))
		own = append(own, env...)
		c.Env = append(own, c.Env...)

		keptMounts := c.VolumeMounts[:0:0]
		for _, m := range c.VolumeMounts {
			if !reserved[m.Name] {
				keptMounts = append(keptMounts, m)
			}
		}
		c.VolumeMounts = append(keptMounts, mounts...)
	}
	for i := range pod.InitContainers {
		inject(&pod.InitContainers[i])
	}
	for i := range pod.Containers {
		inject(&pod.Containers[i])
	}
}
