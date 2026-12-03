package batchsystem

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	commonIL "github.com/interlink-hq/interlink/pkg/interlink"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestVisitContainerEnvironment(t *testing.T) {
	optional := true
	container := v1.Container{
		Name: "main",
		EnvFrom: []v1.EnvFromSource{
			{SecretRef: &v1.SecretEnvSource{LocalObjectReference: v1.LocalObjectReference{Name: "secret"}}},
			{ConfigMapRef: &v1.ConfigMapEnvSource{LocalObjectReference: v1.LocalObjectReference{Name: "missing"}, Optional: &optional}},
			{Prefix: "APP_", ConfigMapRef: &v1.ConfigMapEnvSource{LocalObjectReference: v1.LocalObjectReference{Name: "config"}}},
		},
		Env: []v1.EnvVar{{Name: "APP_KEY", Value: "explicit"}, {Name: "EMPTY"}},
	}
	data := commonIL.RetrievedPodData{
		Pod: v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod"}},
		Containers: []commonIL.RetrievedContainer{{
			Name:       "main",
			Secrets:    []v1.Secret{{ObjectMeta: metav1.ObjectMeta{Name: "secret"}, Data: map[string][]byte{"KEY": []byte("secret-value")}}},
			ConfigMaps: []v1.ConfigMap{{ObjectMeta: metav1.ObjectMeta{Name: "config"}, Data: map[string]string{"KEY": "config-value"}}},
		}},
	}
	var entries []EnvironmentEntry
	var warnings []error
	err := VisitContainerEnvironment(&data, container, func(err error) { warnings = append(warnings, err) }, func(entry EnvironmentEntry) error {
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []EnvironmentEntry{
		{Name: "KEY", Value: "secret-value", Source: "secret", Key: "KEY"},
		{Name: "APP_KEY", Value: "config-value", Source: "config", Key: "KEY"},
		{Name: "APP_KEY", Value: "explicit"},
		{Name: "EMPTY"},
	}
	if !reflect.DeepEqual(entries, want) {
		t.Errorf("entries = %+v, want %+v", entries, want)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0].Error(), "missing") {
		t.Errorf("warnings = %v, want missing optional source", warnings)
	}
}

func TestVisitContainerEnvironmentErrors(t *testing.T) {
	data := commonIL.RetrievedPodData{Pod: v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod"}}, Containers: []commonIL.RetrievedContainer{{Name: "main"}}}
	container := v1.Container{Name: "main", EnvFrom: []v1.EnvFromSource{{SecretRef: &v1.SecretEnvSource{LocalObjectReference: v1.LocalObjectReference{Name: "missing"}}}}}
	if err := VisitContainerEnvironment(&data, container, nil, func(EnvironmentEntry) error { return nil }); err == nil {
		t.Fatal("missing required secret was accepted")
	}

	container.EnvFrom = nil
	container.Env = []v1.EnvVar{{Name: "FIRST"}, {Name: "SECOND"}}
	expected := errors.New("visitor failed")
	calls := 0
	err := VisitContainerEnvironment(&data, container, nil, func(EnvironmentEntry) error {
		calls++
		return expected
	})
	if !errors.Is(err, expected) || calls != 1 {
		t.Fatalf("visitor error %v after %d calls, want first error", err, calls)
	}

	data.Containers = nil
	var warned bool
	calls = 0
	err = VisitContainerEnvironment(&data, container, func(error) { warned = true }, func(EnvironmentEntry) error {
		calls++
		return nil
	})
	if err != nil || !warned || calls != 2 {
		t.Fatalf("missing retrieved container: error %v, warned %v, visited %d", err, warned, calls)
	}
}
