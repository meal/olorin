// Package v1alpha1 contains the Olorin API types.
// +kubebuilder:object:generate=true
// +groupName=olorin.meal.github.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// GroupVersion is the group and version of the Olorin API.
	GroupVersion = schema.GroupVersion{Group: "olorin.meal.github.io", Version: "v1alpha1"}

	// SchemeBuilder registers the types in this package.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds the types in this package to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &Incident{}, &IncidentList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
