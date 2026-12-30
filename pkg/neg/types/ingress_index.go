/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package types

import (
	"fmt"

	v1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"
	"k8s.io/ingress-gce/pkg/utils"
)

const (
	// IngressServiceIndex is the name of the Ingress informer index that maps
	// referenced Service keys (namespace/name) to GLBC Ingresses.
	IngressServiceIndex = "ingressService"
)

// IngressIndexers returns the indexers of the Ingress informer: by namespace
// and by referenced Service key.
func IngressIndexers() cache.Indexers {
	indexers := utils.NewNamespaceIndexer()
	indexers[IngressServiceIndex] = IngressServiceIndexFunc
	return indexers
}

// IngressServiceIndexFunc indexes GLBC Ingresses by the keys (namespace/name)
// of the Services they reference. Non-GLBC Ingresses are not indexed.
func IngressServiceIndexFunc(obj interface{}) ([]string, error) {
	ing, ok := obj.(*v1.Ingress)
	if !ok {
		return nil, fmt.Errorf("unexpected object type %T", obj)
	}
	if ing == nil || !utils.IsGLBCIngress(ing) {
		return nil, nil
	}
	services := sets.New[string]()
	utils.TraverseIngressBackends(ing, func(id utils.ServicePortID) bool {
		services.Insert(utils.ServiceKeyFunc(id.Service.Namespace, id.Service.Name))
		return false
	})
	if services.Len() == 0 {
		return nil, nil
	}
	return sets.List(services), nil
}
