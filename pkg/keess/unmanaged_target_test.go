package keess

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func namespaces(names ...string) *NamespacePoller {
	np := &NamespacePoller{Namespaces: map[string]*PacNamespace{}}
	for _, n := range names {
		np.Namespaces[n] = &PacNamespace{Namespace: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: n}}}
	}
	return np
}

func sourceMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name: name, Namespace: "source", ResourceVersion: "2",
		Labels:      map[string]string{LabelSelector: "namespace"},
		Annotations: map[string]string{NamespaceNameAnnotation: "target"},
	}
}

func targetMeta(name string, managed bool) metav1.ObjectMeta {
	m := metav1.ObjectMeta{Name: name, Namespace: "target"}
	if managed {
		m.Labels = map[string]string{ManagedLabelSelector: "true"}
		m.Annotations = map[string]string{
			SourceClusterAnnotation:         "local",
			SourceNamespaceAnnotation:       "source",
			SourceResourceVersionAnnotation: "1",
		}
	}
	return m
}

func TestSecretSync_UnmanagedTarget(t *testing.T) {
	cases := []struct {
		name     string
		existing *corev1.Secret
		want     string
	}{
		{"unmanaged target is left alone", &corev1.Secret{ObjectMeta: targetMeta("s", false), Data: map[string][]byte{"k": []byte("old")}}, "old"},
		{"managed target is updated", &corev1.Secret{ObjectMeta: targetMeta("s", true), Data: map[string][]byte{"k": []byte("old")}}, "new"},
		{"missing target is created", nil, "new"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewSimpleClientset()
			if tc.existing != nil {
				cs = fake.NewSimpleClientset(tc.existing)
			}
			client := &MockKubeClient{Clientset: cs}
			logger, _ := newMockLogger()
			s := NewSecretSynchronizer(client, map[string]IKubeClient{}, nil, namespaces("source", "target"), logger)

			_ = s.sync(context.Background(), PacSecret{Cluster: "local", Secret: corev1.Secret{
				ObjectMeta: sourceMeta("s"), Data: map[string][]byte{"k": []byte("new")},
			}})

			got, err := client.CoreV1().Secrets("target").Get(context.Background(), "s", metav1.GetOptions{})
			assert.NoError(t, err)
			assert.Equal(t, tc.want, string(got.Data["k"]))
		})
	}
}

func TestConfigMapSync_UnmanagedTarget(t *testing.T) {
	cases := []struct {
		name     string
		existing *corev1.ConfigMap
		want     string
	}{
		{"unmanaged target is left alone", &corev1.ConfigMap{ObjectMeta: targetMeta("c", false), Data: map[string]string{"k": "old"}}, "old"},
		{"managed target is updated", &corev1.ConfigMap{ObjectMeta: targetMeta("c", true), Data: map[string]string{"k": "old"}}, "new"},
		{"missing target is created", nil, "new"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewSimpleClientset()
			if tc.existing != nil {
				cs = fake.NewSimpleClientset(tc.existing)
			}
			client := &MockKubeClient{Clientset: cs}
			logger, _ := newMockLogger()
			s := NewConfigMapSynchronizer(client, map[string]IKubeClient{}, nil, namespaces("source", "target"), logger)

			_ = s.sync(context.Background(), PacConfigMap{Cluster: "local", ConfigMap: corev1.ConfigMap{
				ObjectMeta: sourceMeta("c"), Data: map[string]string{"k": "new"},
			}})

			got, err := client.CoreV1().ConfigMaps("target").Get(context.Background(), "c", metav1.GetOptions{})
			assert.NoError(t, err)
			assert.Equal(t, tc.want, got.Data["k"])
		})
	}
}
