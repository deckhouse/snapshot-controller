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
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v6/apis/volumesnapshot/v1"
	"github.com/sirupsen/logrus"
	kwhlogrus "github.com/slok/kubewebhook/v2/pkg/log/logrus"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	types "k8s.io/apimachinery/pkg/types"
)

func strPtr(s string) *string {
	return &s
}

func newDiscardWebhookLogger() *logrus.Entry {
	l := logrus.New()
	l.SetOutput(io.Discard)
	l.SetLevel(logrus.ErrorLevel)
	return logrus.NewEntry(l)
}

func TestNewVolumeSnapshotMutator(t *testing.T) {
	tests := []struct {
		name              string
		obj               metav1.Object
		pvc               *corev1.PersistentVolumeClaim
		pvcErr            error
		sc                *storagev1.StorageClass
		scErr             error
		wantErr           bool
		wantMutated       bool
		wantSnapshotClass string
	}{
		{
			name:        "non VolumeSnapshot object is ignored",
			obj:         &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod-1"}},
			wantErr:     false,
			wantMutated: false,
		},
		{
			name: "nil PVC name skips mutation",
			obj: &snapshotv1.VolumeSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap-1", Namespace: "default"},
			},
			wantErr:     false,
			wantMutated: false,
		},
		{
			name: "PVC lookup error returns error",
			obj: &snapshotv1.VolumeSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap-1", Namespace: "default"},
				Spec: snapshotv1.VolumeSnapshotSpec{
					Source: snapshotv1.VolumeSnapshotSource{
						PersistentVolumeClaimName: strPtr("pvc-missing"),
					},
				},
			},
			pvcErr:  errors.New("pvc not found"),
			wantErr: true,
		},
		{
			name: "PVC with nil StorageClassName returns error",
			obj: &snapshotv1.VolumeSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap-1", Namespace: "default"},
				Spec: snapshotv1.VolumeSnapshotSpec{
					Source: snapshotv1.VolumeSnapshotSource{
						PersistentVolumeClaimName: strPtr("pvc-1"),
					},
				},
			},
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-1", Namespace: "default"},
			},
			wantErr: true,
		},
		{
			name: "StorageClass lookup error returns error",
			obj: &snapshotv1.VolumeSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap-1", Namespace: "default"},
				Spec: snapshotv1.VolumeSnapshotSpec{
					Source: snapshotv1.VolumeSnapshotSource{
						PersistentVolumeClaimName: strPtr("pvc-1"),
					},
				},
			},
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-1", Namespace: "default"},
				Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("sc-missing")},
			},
			scErr:   errors.New("sc not found"),
			wantErr: true,
		},
		{
			name: "managed StorageClass injects snapshot class when unset",
			obj: &snapshotv1.VolumeSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap-1", Namespace: "default"},
				Spec: snapshotv1.VolumeSnapshotSpec{
					Source: snapshotv1.VolumeSnapshotSource{
						PersistentVolumeClaimName: strPtr("pvc-1"),
					},
				},
			},
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-1", Namespace: "default"},
				Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("sc-managed")},
			},
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sc-managed",
					Labels: map[string]string{
						storageClassManagedbyLabelName: "sds-replicated-volume",
					},
					Annotations: map[string]string{
						storageClassVolumeSnapshotAnnotationName: "vsc-managed",
					},
				},
			},
			wantMutated:       true,
			wantSnapshotClass: "vsc-managed",
		},
		{
			name: "managed StorageClass accepts matching snapshot class",
			obj: &snapshotv1.VolumeSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap-1", Namespace: "default"},
				Spec: snapshotv1.VolumeSnapshotSpec{
					VolumeSnapshotClassName: strPtr("vsc-managed"),
					Source: snapshotv1.VolumeSnapshotSource{
						PersistentVolumeClaimName: strPtr("pvc-1"),
					},
				},
			},
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-1", Namespace: "default"},
				Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("sc-managed")},
			},
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sc-managed",
					Labels: map[string]string{
						storageClassManagedbyLabelName: "sds-replicated-volume",
					},
					Annotations: map[string]string{
						storageClassVolumeSnapshotAnnotationName: "vsc-managed",
					},
				},
			},
			wantMutated:       true,
			wantSnapshotClass: "vsc-managed",
		},
		{
			name: "managed StorageClass rejects mismatched snapshot class",
			obj: &snapshotv1.VolumeSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap-1", Namespace: "default"},
				Spec: snapshotv1.VolumeSnapshotSpec{
					VolumeSnapshotClassName: strPtr("vsc-other"),
					Source: snapshotv1.VolumeSnapshotSource{
						PersistentVolumeClaimName: strPtr("pvc-1"),
					},
				},
			},
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-1", Namespace: "default"},
				Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("sc-managed")},
			},
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sc-managed",
					Labels: map[string]string{
						storageClassManagedbyLabelName: "sds-replicated-volume",
					},
					Annotations: map[string]string{
						storageClassVolumeSnapshotAnnotationName: "vsc-managed",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "managed StorageClass without annotation returns error",
			obj: &snapshotv1.VolumeSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap-1", Namespace: "default"},
				Spec: snapshotv1.VolumeSnapshotSpec{
					Source: snapshotv1.VolumeSnapshotSource{
						PersistentVolumeClaimName: strPtr("pvc-1"),
					},
				},
			},
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-1", Namespace: "default"},
				Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("sc-managed")},
			},
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sc-managed",
					Labels: map[string]string{
						storageClassManagedbyLabelName: "sds-replicated-volume",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "unmanaged StorageClass injects snapshot class when unset",
			obj: &snapshotv1.VolumeSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap-1", Namespace: "default"},
				Spec: snapshotv1.VolumeSnapshotSpec{
					Source: snapshotv1.VolumeSnapshotSource{
						PersistentVolumeClaimName: strPtr("pvc-1"),
					},
				},
			},
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-1", Namespace: "default"},
				Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("sc-custom")},
			},
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sc-custom",
					Annotations: map[string]string{
						storageClassVolumeSnapshotAnnotationName: "vsc-custom",
					},
				},
			},
			wantMutated:       true,
			wantSnapshotClass: "vsc-custom",
		},
		{
			name: "unmanaged StorageClass leaves explicit snapshot class unchanged",
			obj: &snapshotv1.VolumeSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap-1", Namespace: "default"},
				Spec: snapshotv1.VolumeSnapshotSpec{
					VolumeSnapshotClassName: strPtr("vsc-user"),
					Source: snapshotv1.VolumeSnapshotSource{
						PersistentVolumeClaimName: strPtr("pvc-1"),
					},
				},
			},
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-1", Namespace: "default"},
				Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("sc-custom")},
			},
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sc-custom",
					Annotations: map[string]string{
						storageClassVolumeSnapshotAnnotationName: "vsc-custom",
					},
				},
			},
			wantMutated: false,
		},
		{
			name: "unmanaged StorageClass without annotation leaves snapshot unchanged",
			obj: &snapshotv1.VolumeSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap-1", Namespace: "default"},
				Spec: snapshotv1.VolumeSnapshotSpec{
					Source: snapshotv1.VolumeSnapshotSource{
						PersistentVolumeClaimName: strPtr("pvc-1"),
					},
				},
			},
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-1", Namespace: "default"},
				Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("sc-plain")},
			},
			sc: &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{Name: "sc-plain"},
			},
			wantMutated: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lookup := resourceLookup{
				getPVC: func(_ context.Context, _ types.NamespacedName) (*corev1.PersistentVolumeClaim, error) {
					if tc.pvcErr != nil {
						return nil, tc.pvcErr
					}
					return tc.pvc, nil
				},
				getStorageClass: func(_ context.Context, _ types.NamespacedName) (*storagev1.StorageClass, error) {
					if tc.scErr != nil {
						return nil, tc.scErr
					}
					return tc.sc, nil
				},
			}

			mutator, err := newVolumeSnapshotMutator(lookup)
			if err != nil {
				t.Fatalf("newVolumeSnapshotMutator failed: %v", err)
			}

			res, err := mutator(context.Background(), nil, tc.obj)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.wantMutated {
				if res.MutatedObject != nil {
					t.Fatalf("expected nil MutatedObject, got %#v", res.MutatedObject)
				}
				return
			}
			mutated, ok := res.MutatedObject.(*snapshotv1.VolumeSnapshot)
			if !ok || mutated == nil {
				t.Fatalf("expected mutated *VolumeSnapshot, got %T", res.MutatedObject)
			}
			if mutated.Spec.VolumeSnapshotClassName == nil || *mutated.Spec.VolumeSnapshotClassName != tc.wantSnapshotClass {
				t.Fatalf("expected VolumeSnapshotClassName %q, got %v", tc.wantSnapshotClass, mutated.Spec.VolumeSnapshotClassName)
			}
		})
	}
}

func TestGetMutatingWebhookHandlerHTTP(t *testing.T) {
	lookup := resourceLookup{
		getPVC: func(_ context.Context, key types.NamespacedName) (*corev1.PersistentVolumeClaim, error) {
			return &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("sc-managed")},
			}, nil
		},
		getStorageClass: func(_ context.Context, key types.NamespacedName) (*storagev1.StorageClass, error) {
			return &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: key.Name,
					Labels: map[string]string{
						storageClassManagedbyLabelName: "sds-replicated-volume",
					},
					Annotations: map[string]string{
						storageClassVolumeSnapshotAnnotationName: "vsc-managed",
					},
				},
			}, nil
		},
	}

	mutator, err := newVolumeSnapshotMutator(lookup)
	if err != nil {
		t.Fatalf("newVolumeSnapshotMutator failed: %v", err)
	}

	handler, err := GetMutatingWebhookHandler(
		mutator,
		"volumeSnapshotMutation",
		&snapshotv1.VolumeSnapshot{},
		kwhlogrus.NewLogrus(newDiscardWebhookLogger()),
	)
	if err != nil {
		t.Fatalf("GetMutatingWebhookHandler failed: %v", err)
	}

	payload := []byte(`{
		"apiVersion": "admission.k8s.io/v1",
		"kind": "AdmissionReview",
		"request": {
			"uid": "req-1",
			"kind": {"group": "snapshot.storage.k8s.io", "version": "v1", "kind": "VolumeSnapshot"},
			"resource": {"group": "snapshot.storage.k8s.io", "version": "v1", "resource": "volumesnapshots"},
			"namespace": "default",
			"operation": "CREATE",
			"object": {
				"apiVersion": "snapshot.storage.k8s.io/v1",
				"kind": "VolumeSnapshot",
				"metadata": {"name": "snap-1", "namespace": "default"},
				"spec": {"source": {"persistentVolumeClaimName": "pvc-1"}}
			}
		}
	}`)

	req := httptest.NewRequest(http.MethodPost, "/volume-snapshot-mutate", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !json.Valid(rec.Body.Bytes()) {
		t.Fatalf("expected valid JSON response, got: %s", rec.Body.String())
	}
}
