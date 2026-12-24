/*
Copyright 2026 Flant JSC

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

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v6/apis/volumesnapshot/v1"
	kwhlogrus "github.com/slok/kubewebhook/v2/pkg/log/logrus"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	types "k8s.io/apimachinery/pkg/types"
)

const fuzzDriver = "fuzz.csi.example.com"

// fuzzSnapshotClass gives a class of the driver of the volume for the names of an even length only.
func fuzzSnapshotClass(_ context.Context, name string) (*snapshotv1.VolumeSnapshotClass, error) {
	class := &snapshotv1.VolumeSnapshotClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Driver: "other.csi.example.com"}
	if len(name)%2 == 0 {
		class.Driver = fuzzDriver
	}
	return class, nil
}

func FuzzMutatingWebhookHTTP(f *testing.F) {
	// Minimal valid AdmissionReview with a VolumeSnapshot referencing a PVC.
	f.Add(uint8(0), []byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"u1","namespace":"default","operation":"CREATE","object":{"apiVersion":"snapshot.storage.k8s.io/v1","kind":"VolumeSnapshot","metadata":{"name":"s1","namespace":"default"},"spec":{"source":{"persistentVolumeClaimName":"pvc1"}}}}}`))
	// Realistic AdmissionReview with matching volumeSnapshotClassName on a managed StorageClass.
	f.Add(uint8(0), []byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"u2","namespace":"prod","operation":"CREATE","object":{"apiVersion":"snapshot.storage.k8s.io/v1","kind":"VolumeSnapshot","metadata":{"name":"db-snap","namespace":"prod"},"spec":{"volumeSnapshotClassName":"vsc-managed","source":{"persistentVolumeClaimName":"pg-data"}}}}}`))
	// Adversarial AdmissionReview requesting another VolumeSnapshotClass on a managed StorageClass.
	f.Add(uint8(0), []byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"u3","namespace":"tenant","operation":"CREATE","object":{"apiVersion":"snapshot.storage.k8s.io/v1","kind":"VolumeSnapshot","metadata":{"name":"bypass","namespace":"tenant"},"spec":{"volumeSnapshotClassName":"attacker-vsc","source":{"persistentVolumeClaimName":"data"}}}}}`))
	// Boundary case: VolumeSnapshot without persistentVolumeClaimName (nil PVC source).
	f.Add(uint8(1), []byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"u4","namespace":"default","operation":"CREATE","object":{"apiVersion":"snapshot.storage.k8s.io/v1","kind":"VolumeSnapshot","metadata":{"name":"from-content","namespace":"default"},"spec":{"source":{"volumeSnapshotContentName":"content-1"}}}}}`))
	// Boundary case: unmanaged StorageClass with annotation.
	f.Add(uint8(2), []byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"u5","namespace":"default","operation":"CREATE","object":{"apiVersion":"snapshot.storage.k8s.io/v1","kind":"VolumeSnapshot","metadata":{"name":"s5","namespace":"default"},"spec":{"source":{"persistentVolumeClaimName":"pvc5"}}}}}`))
	// Malformed / empty payloads.
	f.Add(uint8(0), []byte(``))
	f.Add(uint8(3), []byte(`{"apiVersion":"admission.k8s.io/v1","request":{`))
	f.Add(uint8(4), []byte(`{}`))

	var mode uint8
	lookup := resourceLookup{
		getPVC: func(_ context.Context, key types.NamespacedName) (*corev1.PersistentVolumeClaim, error) {
			if mode%5 == 4 {
				return nil, errors.New("pvc not found")
			}
			scName := "sc-fuzz"
			return &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &scName},
			}, nil
		},
		getStorageClass: func(_ context.Context, key types.NamespacedName) (*storagev1.StorageClass, error) {
			switch mode % 5 {
			case 0:
				return &storagev1.StorageClass{
					ObjectMeta: metav1.ObjectMeta{
						Name:        key.Name,
						Labels:      map[string]string{storageClassManagedbyLabelName: "sds-replicated-volume"},
						Annotations: map[string]string{storageClassVolumeSnapshotAnnotationName: "vsc-managed"},
					},
				}, nil
			case 1:
				return &storagev1.StorageClass{
					ObjectMeta: metav1.ObjectMeta{
						Name:   key.Name,
						Labels: map[string]string{storageClassManagedbyLabelName: "sds-replicated-volume"},
					},
				}, nil
			case 2:
				return &storagev1.StorageClass{
					ObjectMeta: metav1.ObjectMeta{
						Name:        key.Name,
						Annotations: map[string]string{storageClassVolumeSnapshotAnnotationName: "vsc-unmanaged"},
					},
				}, nil
			default:
				return &storagev1.StorageClass{
					ObjectMeta: metav1.ObjectMeta{Name: key.Name},
				}, nil
			}
		},
		getSnapshotClass: fuzzSnapshotClass,
	}

	mutator, err := newVolumeSnapshotMutator(lookup)
	if err != nil {
		f.Fatalf("newVolumeSnapshotMutator failed: %v", err)
	}

	handler, err := GetMutatingWebhookHandler(
		mutator,
		"volumeSnapshotMutation",
		&snapshotv1.VolumeSnapshot{},
		kwhlogrus.NewLogrus(newDiscardWebhookLogger()),
	)
	if err != nil {
		f.Fatalf("GetMutatingWebhookHandler failed: %v", err)
	}

	f.Fuzz(func(t *testing.T, scMode uint8, body []byte) {
		mode = scMode
		req := httptest.NewRequest(http.MethodPost, "/volume-snapshot-mutate", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)

		if rec.Code < 200 || rec.Code >= 600 {
			t.Fatalf("unexpected HTTP status code: %d", rec.Code)
		}
		if rec.Code == http.StatusOK && !json.Valid(rec.Body.Bytes()) {
			t.Fatalf("HTTP 200 response body is not valid JSON: %q", rec.Body.String())
		}
	})
}

func FuzzVolumeSnapshotMutate(f *testing.F) {
	// Minimal valid managed StorageClass + VolumeSnapshot without requested class.
	f.Add("snap-1", "default", "pvc-1", true, "", false, "sc-1", true, "sds", true, "vsc-1", true)
	// Realistic managed StorageClass + matching requested class.
	f.Add("db-snap", "prod", "pg-pvc", true, "vsc-replicated", true, "replicated-sc", true, "sds-replicated-volume", true, "vsc-replicated", true)
	// Managed StorageClass + another requested class of the same driver, then of another one.
	f.Add("retain-snap", "tenant", "data-pvc", true, "vsc-retain", true, "replicated-sc", true, "sds-replicated-volume", true, "vsc-replicated", true)
	f.Add("evil-snap", "tenant", "data-pvc", true, "other-vsc", true, "replicated-sc", true, "sds-replicated-volume", true, "vsc-replicated", true)
	// Boundary: managed StorageClass missing snapshot class annotation.
	f.Add("snap-no-ann", "default", "pvc-1", true, "", false, "sc-no-ann", true, "sds", true, "", false)
	// Unmanaged StorageClass with annotation and nil requested class.
	f.Add("snap-unmanaged", "default", "pvc-1", true, "", false, "sc-custom", true, "", false, "vsc-custom", true)
	// Boundary: nil PVC name and nil StorageClassName.
	f.Add("snap-nil-pvc", "default", "", false, "", false, "", false, "", false, "", false)
	f.Add("snap-nil-sc", "default", "pvc-1", true, "", false, "", false, "", false, "", false)

	var currentPVC *corev1.PersistentVolumeClaim
	var currentSC *storagev1.StorageClass

	mutator, err := newVolumeSnapshotMutator(resourceLookup{
		getPVC: func(_ context.Context, _ types.NamespacedName) (*corev1.PersistentVolumeClaim, error) {
			return currentPVC, nil
		},
		getStorageClass: func(_ context.Context, _ types.NamespacedName) (*storagev1.StorageClass, error) {
			return currentSC, nil
		},
		getSnapshotClass: fuzzSnapshotClass,
	})
	if err != nil {
		f.Fatalf("newVolumeSnapshotMutator failed: %v", err)
	}

	f.Fuzz(func(
		t *testing.T,
		snapName string,
		namespace string,
		pvcName string,
		hasPVC bool,
		requestedClass string,
		hasRequestedClass bool,
		scName string,
		hasSC bool,
		managedBy string,
		hasManagedBy bool,
		scSnapshotClass string,
		hasSCSnapshotClass bool,
	) {
		snap := &snapshotv1.VolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{
				Name:      snapName,
				Namespace: namespace,
			},
		}
		if hasPVC {
			p := pvcName
			snap.Spec.Source.PersistentVolumeClaimName = &p
		}
		if hasRequestedClass {
			rc := requestedClass
			snap.Spec.VolumeSnapshotClassName = &rc
		}

		currentPVC = &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      pvcName,
				Namespace: namespace,
			},
		}
		if hasSC {
			s := scName
			currentPVC.Spec.StorageClassName = &s
		}

		currentSC = &storagev1.StorageClass{
			ObjectMeta: metav1.ObjectMeta{
				Name: scName,
			},
			Provisioner: fuzzDriver,
		}
		if hasManagedBy {
			currentSC.Labels = map[string]string{
				storageClassManagedbyLabelName: managedBy,
			}
		}
		if hasSCSnapshotClass {
			currentSC.Annotations = map[string]string{
				storageClassVolumeSnapshotAnnotationName: scSnapshotClass,
			}
		}

		res, err := mutator(context.Background(), nil, snap)

		if !hasPVC {
			if err != nil || res.MutatedObject != nil {
				t.Fatalf("nil PVC source must skip mutation cleanly, got res=%#v err=%v", res, err)
			}
			return
		}
		if !hasSC {
			if err == nil {
				t.Fatalf("nil StorageClassName on PVC must return error")
			}
			return
		}

		if hasManagedBy {
			if hasRequestedClass {
				if sameDriver := len(requestedClass)%2 == 0; sameDriver != (err == nil) {
					t.Fatalf("requested VolumeSnapshotClass %q, same driver: %t, got error: %v", requestedClass, sameDriver, err)
				}
				if *snap.Spec.VolumeSnapshotClassName != requestedClass {
					t.Fatalf("requested VolumeSnapshotClass %q was replaced with %q", requestedClass, *snap.Spec.VolumeSnapshotClassName)
				}
				return
			}
			if !hasSCSnapshotClass {
				if err == nil {
					t.Fatalf("managed StorageClass without snapshot annotation must return error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for valid managed StorageClass: %v", err)
			}
			mutated, ok := res.MutatedObject.(*snapshotv1.VolumeSnapshot)
			if !ok || mutated.Spec.VolumeSnapshotClassName == nil || *mutated.Spec.VolumeSnapshotClassName != scSnapshotClass {
				t.Fatalf("expected VolumeSnapshotClassName=%q on mutated object, got %#v", scSnapshotClass, res.MutatedObject)
			}
			return
		}

		if err != nil {
			t.Fatalf("unmanaged StorageClass must not return error: %v", err)
		}
		if !hasRequestedClass && hasSCSnapshotClass {
			mutated, ok := res.MutatedObject.(*snapshotv1.VolumeSnapshot)
			if !ok || mutated.Spec.VolumeSnapshotClassName == nil || *mutated.Spec.VolumeSnapshotClassName != scSnapshotClass {
				t.Fatalf("expected VolumeSnapshotClassName=%q on unmanaged StorageClass with annotation, got %#v", scSnapshotClass, res.MutatedObject)
			}
		}
	})
}
