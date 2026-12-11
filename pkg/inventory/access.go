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

package inventory

import (
	stderrors "errors"
	"fmt"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"aicr.run/pkg/errors"
)

var errPageBudgetExceeded = stderrors.New("inventory page budget exhausted")

// readAccess is request-local API scope and a shared List-call budget.
// A nil value preserves the internal readers' cluster-wide, unlimited defaults.
type readAccess struct {
	namespaces     []string
	argoNamespaces []string
	maxPages       int
	pages          int
}

func (o Options) scope() scope {
	within := deployerScope(o.Deployer, o.Components)
	within.access = &readAccess{namespaces: slices.Clone(o.Namespaces),
		argoNamespaces: slices.Clone(o.ArgoNamespaces), maxPages: o.MaxPages}

	return within
}

func (a *readAccess) listNamespaces() []string {
	if a == nil || len(a.namespaces) == 0 {
		return []string{metav1.NamespaceAll}
	}

	return a.namespaces
}

func (a *readAccess) listArgoNamespaces() []string {
	if a == nil || len(a.namespaces) == 0 {
		return []string{metav1.NamespaceAll}
	}
	if len(a.argoNamespaces) == 0 {
		return []string{argoDefaultNamespace}
	}

	return a.argoNamespaces
}

// beforeList checks admission before network work, including auxiliary reads.
func (a *readAccess) beforeList(namespace, resource string) error {
	return a.beforeListIn(namespace, resource, a.listNamespaces())
}

func (a *readAccess) beforeListIn(namespace, resource string, namespaces []string) error {
	if a == nil {
		return nil
	}
	if !slices.Contains(namespaces, metav1.NamespaceAll) && !slices.Contains(namespaces, namespace) {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("inventory read of %s in namespace %q is outside the requested namespaces", resource, namespace))
	}
	if a.maxPages > 0 && a.pages >= a.maxPages {
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("inventory MaxPages limit of %d reached while listing %s; no complete result is available",
				a.maxPages, resource), errPageBudgetExceeded)
	}
	a.pages++

	return nil
}

// listScope describes the scope of a failed List.
func listScope(namespace string) string {
	if namespace == metav1.NamespaceAll {
		return "across all namespaces"
	}

	return fmt.Sprintf("in namespace %q", namespace)
}

// listPermissionScope describes the permission scope needed by a failed List.
func listPermissionScope(namespace string) string {
	if namespace == metav1.NamespaceAll {
		return "at cluster scope"
	}

	return listScope(namespace)
}
