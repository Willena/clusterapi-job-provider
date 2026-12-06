package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/willena/clusterapi-job-provider/api/v1alpha1"
)

// maxMessageLength is the limit of StepStatus.message.
const maxMessageLength = 2048

// Runner runs steps as Jobs.
type Runner struct {
	Client client.Client
}

// ParseOutput parses the termination message of an output container. An empty message is a valid, empty output.
func ParseOutput(message string) (StepOutput, error) {
	var out StepOutput
	if strings.TrimSpace(message) == "" {
		return out, nil
	}
	if err := json.Unmarshal([]byte(message), &out); err != nil {
		return StepOutput{}, fmt.Errorf("invalid step output (expected a JSON object): %w", err)
	}
	return out, nil
}

// Reconcile runs the steps of req.Stage strictly in order and returns the new statuses of all stages.
// It stops at the first step that is not finished. A step that finishes lets the next one start in the same
// call. It never infers success from the existence of a Job: only the recorded status counts.
// It is idempotent.
func (r *Runner) Reconcile(ctx context.Context, req Request) (Result, error) {
	if req.Owner == nil || req.Scheme == nil {
		return Result{}, errors.New("request needs an Owner and a Scheme")
	}
	if req.Stage != v1alpha1.CreateStage && req.Stage != v1alpha1.DeleteStage {
		return Result{}, fmt.Errorf("unknown stage %q", req.Stage)
	}

	var res Result
	stage := make([]v1alpha1.StepStatus, len(req.Steps))
	var other []v1alpha1.StepStatus
	existing := map[string]v1alpha1.StepStatus{}
	for _, st := range req.Statuses {
		if st.Stage == req.Stage {
			existing[st.Name] = st
		} else {
			other = append(other, st)
		}
	}
	for i, step := range req.Steps {
		if st, ok := existing[step.Name]; ok {
			stage[i] = *st.DeepCopy()
		} else {
			stage[i] = v1alpha1.StepStatus{Name: step.Name, Stage: req.Stage, Phase: v1alpha1.StepPending}
		}
		if stage[i].Phase == "" {
			stage[i].Phase = v1alpha1.StepPending
		}
	}

	outputs := map[string]map[string]string{}
	for k, v := range req.Outputs {
		outputs[k] = v
	}

	err := r.runSteps(ctx, &req, stage, outputs, &res)
	res.Statuses = mergeStatuses(req.Stage, stage, other)
	return res, err
}

func mergeStatuses(stageName v1alpha1.StepStage, stage, other []v1alpha1.StepStatus) []v1alpha1.StepStatus {
	out := make([]v1alpha1.StepStatus, 0, len(stage)+len(other))
	if stageName == v1alpha1.CreateStage {
		out = append(out, stage...)
		out = append(out, other...)
	} else {
		out = append(out, other...)
		out = append(out, stage...)
	}
	return out
}

func (r *Runner) runSteps(ctx context.Context, req *Request, stage []v1alpha1.StepStatus, outputs map[string]map[string]string, res *Result) error {
	for i, step := range req.Steps {
		st := &stage[i]
		jobName := JobName(req.Owner.GetName(), req.Stage, step.Name)
		resetNow := false

		if st.Phase == v1alpha1.StepFailed && req.RetryFailed {
			if err := r.deleteJob(ctx, req.Owner.GetNamespace(), jobName); err != nil {
				return err
			}
			st.Phase = v1alpha1.StepPending
			st.Message = ""
			st.CompletionTime = nil
			st.StartTime = nil
			resetNow = true
		}

		switch st.Phase {
		case v1alpha1.StepSucceeded:
			continue

		case v1alpha1.StepFailed:
			if r.stopOnFailure(req, step, st, res) {
				return nil
			}
			continue

		case v1alpha1.StepRunning:
			job, err := r.getJob(ctx, req.Owner.GetNamespace(), jobName)
			if err != nil {
				return err
			}
			if job == nil {
				// The Job vanished while the status says Running (cancelled or garbage collected).
				// Success is only ever read from the status, so it is safe to create it again.
				created, err := r.createJob(ctx, req, step, st, outputs, false)
				if err != nil {
					return err
				}
				if created != nil && created.failed {
					if r.stopOnFailure(req, step, st, res) {
						return nil
					}
					continue
				}
				res.Running, res.RunningStep = true, step.Name
				return nil
			}
			done, err := r.observe(ctx, req, step, st, job, outputs, res)
			if err != nil {
				return err
			}
			if !done {
				return nil
			}
			if st.Phase == v1alpha1.StepFailed {
				if r.stopOnFailure(req, step, st, res) {
					return nil
				}
			}

		default: // Pending
			created, err := r.createJob(ctx, req, step, st, outputs, resetNow)
			if err != nil {
				return err
			}
			switch {
			case created == nil:
				// The previous Job is still terminating; try again when it is gone.
				res.Running, res.RunningStep = true, step.Name
				return nil
			case created.failed:
				if r.stopOnFailure(req, step, st, res) {
					return nil
				}
				continue
			case created.existing != nil:
				done, err := r.observe(ctx, req, step, st, created.existing, outputs, res)
				if err != nil {
					return err
				}
				if !done {
					return nil
				}
				if st.Phase == v1alpha1.StepFailed && r.stopOnFailure(req, step, st, res) {
					return nil
				}
			default:
				res.Running, res.RunningStep = true, step.Name
				return nil
			}
		}
	}
	res.Done = true
	return nil
}

// stopOnFailure records a failed step in res. It returns true when the stage cannot go on.
func (r *Runner) stopOnFailure(req *Request, step v1alpha1.Step, st *v1alpha1.StepStatus, res *Result) bool {
	if req.Stage == v1alpha1.DeleteStage && step.ContinueOnFailure {
		res.DelayedFailure = true
		return false
	}
	res.Failed = true
	res.FailedStep = step.Name
	res.FailedJob = st.JobName
	res.FailedPod = st.PodName
	res.Message = st.Message
	return true
}

type createOutcome struct {
	// failed: the step definition is invalid, st is Failed.
	failed bool
	// existing: the Job already existed, st is Running and the Job still has to be observed.
	existing *batchv1.Job
}

// createJob builds and creates the Job of a step and moves st to Running. It returns:
//   - nil, nil when the Job cannot be created yet (a previous Job is still terminating, or the existing
//     Job is not visible yet); st is left untouched,
//   - an outcome otherwise.
func (r *Runner) createJob(ctx context.Context, req *Request, step v1alpha1.Step, st *v1alpha1.StepStatus, outputs map[string]map[string]string, afterReset bool) (*createOutcome, error) {
	built := *req
	built.Outputs = outputs
	job, err := r.BuildJob(ctx, built, step)
	if err != nil {
		var sf *stepFailure
		if errors.As(err, &sf) {
			now := metav1.Now()
			st.Phase = v1alpha1.StepFailed
			st.Message = truncate(sf.msg, maxMessageLength)
			st.CompletionTime = &now
			return &createOutcome{failed: true}, nil
		}
		return nil, err
	}

	err = r.Client.Create(ctx, job)
	switch {
	case err == nil:
		markStarted(st, job.Name)
		return &createOutcome{}, nil
	case apierrors.IsAlreadyExists(err):
		existing, gerr := r.getJob(ctx, job.Namespace, job.Name)
		if gerr != nil {
			return nil, gerr
		}
		if existing == nil {
			return nil, nil
		}
		if existing.DeletionTimestamp != nil || (afterReset && jobFinished(existing) != "") {
			return nil, nil
		}
		if st.Phase != v1alpha1.StepRunning {
			markStarted(st, existing.Name)
		}
		return &createOutcome{existing: existing}, nil
	default:
		return nil, fmt.Errorf("creating Job %s/%s: %w", job.Namespace, job.Name, err)
	}
}

func markStarted(st *v1alpha1.StepStatus, jobName string) {
	now := metav1.Now()
	st.Phase = v1alpha1.StepRunning
	st.JobName = jobName
	st.Attempts++
	st.StartTime = &now
	st.CompletionTime = nil
	st.Message = ""
}

const (
	jobComplete = string(batchv1.JobComplete)
	jobFailed   = string(batchv1.JobFailed)
)

// jobFinished returns "Complete" or "Failed" when the Job has a terminal condition, else "".
func jobFinished(job *batchv1.Job) string {
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch string(c.Type) {
		case jobComplete:
			return jobComplete
		case jobFailed:
			return jobFailed
		}
	}
	return ""
}

func jobCondition(job *batchv1.Job, t string) *batchv1.JobCondition {
	for i := range job.Status.Conditions {
		if string(job.Status.Conditions[i].Type) == t && job.Status.Conditions[i].Status == corev1.ConditionTrue {
			return &job.Status.Conditions[i]
		}
	}
	return nil
}

// observe updates st from the state of its Job. It returns true when the step is finished (Succeeded or Failed).
func (r *Runner) observe(ctx context.Context, req *Request, step v1alpha1.Step, st *v1alpha1.StepStatus, job *batchv1.Job, outputs map[string]map[string]string, res *Result) (bool, error) {
	switch jobFinished(job) {
	case jobComplete:
		pod, err := r.findPod(ctx, job, true)
		if err != nil {
			return false, err
		}
		now := metav1.Now()
		st.CompletionTime = &now
		if pod == nil {
			st.Phase = v1alpha1.StepFailed
			st.Message = truncate(fmt.Sprintf("Job %s completed but its pod was not found, so the step output could not be read", job.Name), maxMessageLength)
			return true, nil
		}
		st.PodName = pod.Name
		container := step.OutputContainer
		if container == "" && len(job.Spec.Template.Spec.Containers) > 0 {
			container = job.Spec.Template.Spec.Containers[0].Name
		}
		message, observed := terminationMessage(pod, container)
		if !observed && containerInSpec(job, container) {
			// The Job informer can be ahead of the Pod informer: an unterminated container in the cache is not an
			// empty output. Wait for the pod status instead of recording a success without its output.
			st.CompletionTime = nil
			res.Running, res.RunningStep = true, step.Name
			return false, nil
		}
		out, err := ParseOutput(message)
		if err != nil {
			st.Phase = v1alpha1.StepFailed
			st.Message = truncate(fmt.Sprintf("Job %s: container %q: %v", job.Name, container, err), maxMessageLength)
			return true, nil
		}
		st.Phase = v1alpha1.StepSucceeded
		st.Message = ""
		res.Completed = append(res.Completed, CompletedStep{Name: step.Name, Output: out})
		if len(out.Outputs) > 0 {
			outputs[step.Name] = out.Outputs
		}
		return true, nil

	case jobFailed:
		c := jobCondition(job, jobFailed)
		msg := fmt.Sprintf("Job %s failed", job.Name)
		if c != nil && (c.Reason != "" || c.Message != "") {
			msg = fmt.Sprintf("%s: %s: %s", msg, c.Reason, c.Message)
		}
		now := metav1.Now()
		pod, err := r.findPod(ctx, job, false)
		if err != nil {
			return false, err
		}
		if pod != nil {
			st.PodName = pod.Name
		}
		st.Phase = v1alpha1.StepFailed
		st.Message = truncate(strings.TrimRight(msg, ": "), maxMessageLength)
		st.CompletionTime = &now
		return true, nil
	}
	res.Running, res.RunningStep = true, step.Name
	return false, nil
}

// terminationMessage returns the termination message of a container, and whether the container was seen terminated.
func terminationMessage(pod *corev1.Pod, container string) (string, bool) {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == container && cs.State.Terminated != nil {
			return cs.State.Terminated.Message, true
		}
	}
	return "", false
}

func containerInSpec(job *batchv1.Job, name string) bool {
	for _, c := range job.Spec.Template.Spec.Containers {
		if c.Name == name {
			return true
		}
	}
	return false
}

// findPod returns the most relevant pod of a Job: for a succeeded Job the newest succeeded pod, otherwise the newest pod.
func (r *Runner) findPod(ctx context.Context, job *batchv1.Job, preferSucceeded bool) (*corev1.Pod, error) {
	var list corev1.PodList
	if err := r.Client.List(ctx, &list, client.InNamespace(job.Namespace), client.MatchingLabels{"job-name": job.Name}); err != nil {
		return nil, fmt.Errorf("listing pods of Job %s/%s: %w", job.Namespace, job.Name, err)
	}
	var pods []corev1.Pod
	for _, p := range list.Items {
		if ref := metav1.GetControllerOf(&p); ref != nil && job.UID != "" && ref.UID != job.UID {
			continue
		}
		pods = append(pods, p)
	}
	if len(pods) == 0 {
		return nil, nil
	}
	sort.Slice(pods, func(i, j int) bool {
		if !pods[i].CreationTimestamp.Equal(&pods[j].CreationTimestamp) {
			return pods[j].CreationTimestamp.Before(&pods[i].CreationTimestamp)
		}
		return pods[i].Name > pods[j].Name
	})
	if preferSucceeded {
		for i := range pods {
			if pods[i].Status.Phase == corev1.PodSucceeded {
				return &pods[i], nil
			}
		}
	}
	return &pods[0], nil
}

// getJob returns nil when the Job does not exist.
func (r *Runner) getJob(ctx context.Context, namespace, name string) (*batchv1.Job, error) {
	var job batchv1.Job
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &job); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("getting Job %s/%s: %w", namespace, name, err)
	}
	return &job, nil
}

func (r *Runner) deleteJob(ctx context.Context, namespace, name string) error {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	err := r.Client.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting Job %s/%s: %w", namespace, name, err)
	}
	return nil
}

// Cancel deletes the Jobs of the given stage that are not finished (used when deletion starts while a
// create Job is running). Finished Jobs are left in place. It can be called repeatedly.
func (r *Runner) Cancel(ctx context.Context, owner client.Object, stage v1alpha1.StepStage) error {
	key, value := ownerLabel(owner)
	var jobs batchv1.JobList
	if err := r.Client.List(ctx, &jobs, client.InNamespace(owner.GetNamespace()), client.MatchingLabels{
		key:                 value,
		v1alpha1.StageLabel: string(stage),
	}); err != nil {
		return fmt.Errorf("listing Jobs of %s/%s: %w", owner.GetNamespace(), owner.GetName(), err)
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if job.DeletionTimestamp != nil || jobFinished(job) != "" {
			continue
		}
		if err := r.deleteJob(ctx, job.Namespace, job.Name); err != nil {
			return err
		}
	}
	return nil
}

// StatePVCName returns the name of the state PVC of an owner.
func StatePVCName(owner client.Object) string {
	return owner.GetName() + "-state"
}

// EnsureStatePVC creates the PVC "<owner-name>-state" (owned by owner, labelled) if it does not exist and
// returns its name. Idempotent.
func (r *Runner) EnsureStatePVC(ctx context.Context, owner client.Object, spec StateRequest) (string, error) {
	if spec.Spec == nil {
		return "", errors.New("state spec is required")
	}
	if spec.Scheme == nil {
		return "", errors.New("scheme is required")
	}
	name := StatePVCName(owner)
	key := client.ObjectKey{Namespace: owner.GetNamespace(), Name: name}
	var existing corev1.PersistentVolumeClaim
	err := r.Client.Get(ctx, key, &existing)
	if err == nil {
		if existing.DeletionTimestamp != nil {
			return "", fmt.Errorf("state PVC %s is being deleted", key)
		}
		return name, nil
	}
	if !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("getting state PVC %s: %w", key, err)
	}

	ownerKey, ownerValue := ownerLabel(owner)
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: owner.GetNamespace(),
			Labels:    map[string]string{ownerKey: ownerValue},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: spec.Spec.StorageClassName,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: spec.Spec.Size},
			},
		},
	}
	if err := controllerutil.SetControllerReference(owner, pvc, spec.Scheme); err != nil {
		return "", fmt.Errorf("setting owner reference on state PVC: %w", err)
	}
	if err := r.Client.Create(ctx, pvc); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", fmt.Errorf("creating state PVC %s: %w", key, err)
	}
	return name, nil
}

// DeleteStatePVC deletes the state PVC of the owner if it exists.
func (r *Runner) DeleteStatePVC(ctx context.Context, owner client.Object) error {
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: owner.GetNamespace(), Name: StatePVCName(owner)}}
	err := r.Client.Delete(ctx, pvc, client.PropagationPolicy(metav1.DeletePropagationBackground))
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting state PVC %s/%s: %w", pvc.Namespace, pvc.Name, err)
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}
