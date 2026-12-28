// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"cmp"
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"aicr.run/pkg/defaults"
	aicrErrors "aicr.run/pkg/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
)

// jobSetNameKey is the label JobSet puts on the Jobs and pods it creates.
const jobSetNameKey = "jobset.sigs.k8s.io/jobset-name"

var jobSetGVR = schema.GroupVersionResource{
	Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets",
}

// creTeardownEvidence records what is left of the workloads the CRE Jobs in
// jobNames started: each TrainJob, its JobSet and Jobs, and the pods, with the
// deletion timestamp, finalizers and owners that show which one holds up the
// others. A read that fails is reported in place of its result. Pod specs are
// not included.
func creTeardownEvidence(
	ctx context.Context,
	client dynamic.Interface,
	clientset kubernetes.Interface,
	namespace string,
	jobNames []string,
) *evidenceBuffer {

	out := newEvidenceBuffer(defaults.WaitEvidenceMaxLines, defaults.WaitEvidenceMaxBytes)
	evidenceCtx, cancel := evidenceContext(ctx)
	defer cancel()
	if evidenceCtx.Err() != nil {
		out.addf("not read: the check was interrupted")
		return out
	}
	if len(jobNames) > defaults.WaitEvidenceMaxObjects {
		out.addf("reading the first %d of %d CRE Jobs", defaults.WaitEvidenceMaxObjects, len(jobNames))
		jobNames = jobNames[:defaults.WaitEvidenceMaxObjects]
	}
	byCREJob := metav1.ListOptions{
		LabelSelector: creLabelJob + " in (" + strings.Join(jobNames, ",") + ")",
		Limit:         defaults.WaitEvidenceListLimit,
	}

	trainJobs, trainJobsErr := listCREObjects(evidenceCtx, client, trainJobGVR, namespace, byCREJob)
	jobSets, jobSetsErr := listCREObjects(evidenceCtx, client, jobSetGVR, namespace,
		metav1.ListOptions{Limit: defaults.WaitEvidenceListLimit})

	// Trainer names a JobSet after its TrainJob, and CRE's label finds one whose
	// TrainJob is already gone.
	var jobSetNames []string
	for _, trainJob := range trainJobs {
		jobSetNames = append(jobSetNames, trainJob.GetName())
	}
	jobSets = slices.DeleteFunc(jobSets, func(o creEvidenceObject) bool {
		return !slices.Contains(jobSetNames, o.GetName()) && !slices.Contains(jobNames, o.GetLabels()[creLabelJob])
	})
	for _, jobSet := range jobSets {
		jobSetNames = append(jobSetNames, jobSet.GetName())
	}
	addCREObjects(out, "TrainJob", trainJobs, trainJobsErr)
	addCREObjects(out, "JobSet", jobSets, jobSetsErr)

	if clientset == nil {
		out.addf("Job, Pod: not read: no Kubernetes client")
		return out
	}
	pods, podsErr := listCREPods(evidenceCtx, clientset, namespace, byCREJob)
	for _, pod := range pods {
		if name := pod.GetLabels()[jobSetNameKey]; name != "" {
			jobSetNames = append(jobSetNames, name)
		}
	}
	slices.Sort(jobSetNames)
	jobSetNames = slices.Compact(jobSetNames)
	if len(jobSetNames) > 0 {
		// CRE keeps its job label off the MPI launcher, so that pod is found by
		// its JobSet.
		byJobSet, err := listCREPods(evidenceCtx, clientset, namespace, jobSetListOptions(jobSetNames))
		podsErr = stderrors.Join(podsErr, err)
		for _, pod := range byJobSet {
			if !slices.ContainsFunc(pods, func(o creEvidenceObject) bool { return o.GetName() == pod.GetName() }) {
				pods = append(pods, pod)
			}
		}
	}
	jobs, jobsErr := listJobSetJobs(evidenceCtx, clientset, namespace, jobSetNames)
	addCREObjects(out, "Job", jobs, jobsErr)
	addCREObjects(out, "Pod", pods, podsErr)
	return out
}

// creEvidenceObject is one object of the teardown evidence, with its state
// already rendered.
type creEvidenceObject struct {
	metav1.Object
	state string
}

func listCREObjects(
	ctx context.Context,
	client dynamic.Interface,
	gvr schema.GroupVersionResource,
	namespace string,
	opts metav1.ListOptions,
) ([]creEvidenceObject, error) {

	listCtx, cancel := context.WithTimeout(ctx, defaults.WaitEvidenceRequestTimeout)
	defer cancel()
	list, err := client.Resource(gvr).Namespace(namespace).List(listCtx, opts)
	if err != nil {
		return nil, aicrErrors.Wrap(aicrErrors.ErrCodeInternal, "failed to list "+gvr.Resource, err)
	}
	out := make([]creEvidenceObject, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, creEvidenceObject{&list.Items[i], conditionsEvidence(&list.Items[i])})
	}
	return out, partialListError(list.GetContinue())
}

func listCREPods(ctx context.Context, clientset kubernetes.Interface, namespace string, opts metav1.ListOptions) ([]creEvidenceObject, error) {
	listCtx, cancel := context.WithTimeout(ctx, defaults.WaitEvidenceRequestTimeout)
	defer cancel()
	list, err := clientset.CoreV1().Pods(namespace).List(listCtx, opts)
	if err != nil {
		return nil, aicrErrors.Wrap(aicrErrors.ErrCodeInternal, "failed to list pods", err)
	}
	out := make([]creEvidenceObject, 0, len(list.Items))
	for i := range list.Items {
		pod := &list.Items[i]
		out = append(out, creEvidenceObject{pod,
			fmt.Sprintf("phase=%s node=%s", pod.Status.Phase, cmp.Or(pod.Spec.NodeName, evidenceNone))})
	}
	return out, partialListError(list.GetContinue())
}

// jobSetListOptions selects what the named JobSets created.
func jobSetListOptions(names []string) metav1.ListOptions {
	return metav1.ListOptions{
		LabelSelector: jobSetNameKey + " in (" + strings.Join(names, ",") + ")",
		Limit:         defaults.WaitEvidenceListLimit,
	}
}

func listJobSetJobs(ctx context.Context, clientset kubernetes.Interface, namespace string, jobSetNames []string) ([]creEvidenceObject, error) {
	if len(jobSetNames) == 0 {
		return nil, nil
	}
	listCtx, cancel := context.WithTimeout(ctx, defaults.WaitEvidenceRequestTimeout)
	defer cancel()
	list, err := clientset.BatchV1().Jobs(namespace).List(listCtx, jobSetListOptions(jobSetNames))
	if err != nil {
		return nil, aicrErrors.Wrap(aicrErrors.ErrCodeInternal, "failed to list Jobs", err)
	}
	out := make([]creEvidenceObject, 0, len(list.Items))
	for i := range list.Items {
		job := &list.Items[i]
		out = append(out, creEvidenceObject{job, fmt.Sprintf("active=%d succeeded=%d failed=%d terminating=%d",
			job.Status.Active, job.Status.Succeeded, job.Status.Failed, ptr.Deref(job.Status.Terminating, 0))})
	}
	return out, partialListError(list.GetContinue())
}

// partialListError reports that a List had more results than its first page,
// the only one read.
func partialListError(continueToken string) error {
	if continueToken == "" {
		return nil
	}
	return aicrErrors.New(aicrErrors.ErrCodeUnavailable,
		fmt.Sprintf("only the first %d objects were read", defaults.WaitEvidenceListLimit))
}

// addCREObjects records one line per object, those being deleted first. A
// failed or partial read is reported ahead of the objects that were read.
func addCREObjects(out *evidenceBuffer, kind string, objects []creEvidenceObject, err error) {
	if err != nil {
		out.addf("%s: not fully read: %v", kind, err)
	} else if len(objects) == 0 {
		out.addf("%s: %s", kind, evidenceNone)
		return
	}
	slices.SortStableFunc(objects, func(a, b creEvidenceObject) int {
		if da, db := a.GetDeletionTimestamp() != nil, b.GetDeletionTimestamp() != nil; da != db {
			if da {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.GetName(), b.GetName())
	})
	for i, object := range objects {
		if i == defaults.WaitEvidenceMaxObjects {
			out.addf("%s: %d more not listed", kind, len(objects)-i)
			return
		}
		deleted := evidenceNone
		if ts := object.GetDeletionTimestamp(); ts != nil {
			deleted = ts.UTC().Format(time.RFC3339)
		}
		owners := make([]string, 0, len(object.GetOwnerReferences()))
		for _, ref := range object.GetOwnerReferences() {
			owner := ref.Kind + "/" + ref.Name
			// Only a blocking reference holds up its owner's foreground deletion.
			if ptr.Deref(ref.BlockOwnerDeletion, false) {
				owner += "(blocking)"
			}
			owners = append(owners, owner)
		}
		out.addf("%s/%s deletionTimestamp=%s finalizers=[%s] owners=[%s] %s", kind, object.GetName(), deleted,
			strings.Join(object.GetFinalizers(), ","), strings.Join(owners, ","), object.state)
	}
}

// conditionsEvidence renders status.conditions without their messages.
func conditionsEvidence(obj *unstructured.Unstructured) string {
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	parts := make([]string, 0, len(conditions))
	for _, raw := range conditions {
		if c, ok := raw.(map[string]any); ok {
			parts = append(parts, fmt.Sprintf("%v=%v(%v)", c["type"], c["status"], c["reason"]))
		}
	}
	return "conditions=[" + strings.Join(parts, ",") + "]"
}
