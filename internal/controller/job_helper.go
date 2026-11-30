package controllers

import (
	"context"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// createIfNotExists creates obj unless an object of the same kind, name and
// namespace already exists. It returns true only when it created the object.
//
// If owner is not nil, an existing object is accepted only when owner controls
// it. An object with another controller, e.g. a leftover of a deleted TestRun
// with the same name, is an error, so that it is never adopted by mistake.
func createIfNotExists(ctx context.Context, k8sClient client.Client, obj client.Object, owner metav1.Object) (bool, error) {
	existing := obj.DeepCopyObject().(client.Object)
	err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), existing)
	if err == nil {
		if owner != nil && !metav1.IsControlledBy(existing, owner) {
			return false, fmt.Errorf("%s exists but is not controlled by %s; make sure you've deleted your previous run", obj.GetName(), owner.GetName())
		}
		return false, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}

	err = k8sClient.Create(ctx, obj)
	if apierrors.IsAlreadyExists(err) && owner == nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return true, nil
}

func createJobIfNotExists(ctx context.Context, k8sClient client.Client, job *batchv1.Job) (bool, error) {
	return createIfNotExists(ctx, k8sClient, job, nil)
}
