/*
Copyright 2026 The LocalModelCache Authors.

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

package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	uberzap "go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

func TestQuietLogsErrorsOfNormalOperationAsInformation(t *testing.T) {
	resource := schema.GroupResource{Group: "local.cache.ai", Resource: "kernelcaches"}
	terminating := apierrors.NewForbidden(resource, "cache", errors.New("unable to create new content in namespace team because it is being terminated"))
	terminating.ErrStatus.Details.Causes = append(terminating.ErrStatus.Details.Causes, metav1.StatusCause{Type: corev1.NamespaceTerminatingCause})
	conflict := apierrors.NewConflict(resource, "cache", errors.New("the object has been modified"))
	deleted := fmt.Errorf("PersistentVolumeClaim team/m %w", ErrBeingDeleted)
	quota := apierrors.NewForbidden(resource, "cache", errors.New("exceeded quota"))
	var none error
	for name, test := range map[string]struct {
		err   error
		level string
	}{
		"a conflict":                   {err: apierrors.NewConflict(resource, "cache", errors.New("the object has been modified")), level: "info"},
		"a wrapped conflict":           {err: fmt.Errorf("update status: %w", apierrors.NewConflict(resource, "cache", nil)), level: "info"},
		"a namespace that is deleted":  {err: fmt.Errorf("create claim: %w", terminating), level: "info"},
		"an object that is deleted":    {err: fmt.Errorf("PersistentVolumeClaim team/m %w", ErrBeingDeleted), level: "info"},
		"forbidden for another reason": {err: apierrors.NewForbidden(resource, "cache", errors.New("no")), level: "error"},
		"an object that exists":        {err: apierrors.NewAlreadyExists(resource, "cache"), level: "error"},
		"anything else":                {err: errors.New("connection refused"), level: "error"},
		"no error":                     {level: "error"},
		// A reconciler joins the errors of several objects.
		"only errors of normal operation":                     {err: errors.Join(conflict, terminating, deleted), level: "info"},
		"another error after one of them":                     {err: errors.Join(deleted, quota), level: "error"},
		"another error before one of them":                    {err: errors.Join(quota, conflict), level: "error"},
		"another error in a wrapped join":                     {err: fmt.Errorf("reconcile claims: %w", errors.Join(conflict, quota)), level: "error"},
		"another error in a join of a join":                   {err: errors.Join(conflict, fmt.Errorf("claims: %w", errors.Join(deleted, quota))), level: "error"},
		"only errors of normal operation in a join of a join": {err: errors.Join(conflict, fmt.Errorf("claims: %w", errors.Join(deleted, terminating))), level: "info"},
		"nothing wrapped by mistake":                          {err: fmt.Errorf("claims: %w, %w", none, none), level: "error"},
	} {
		t.Run(name, func(t *testing.T) {
			out := &bytes.Buffer{}
			logger := Quiet(zap.New(zap.WriteTo(out))).WithName("controller").WithValues("namespace", "team")
			logger.Error(test.err, "Reconciler error", "name", "cache")

			line := map[string]any{}
			require.NoError(t, json.Unmarshal(out.Bytes(), &line), out.String())
			require.Equal(t, test.level, line["level"])
			require.Equal(t, "Reconciler error", line["msg"])
			require.Equal(t, "controller", line["logger"])
			require.Equal(t, "team", line["namespace"])
			require.Equal(t, "cache", line["name"])
			if test.level == "info" {
				require.Equal(t, test.err.Error(), line["reason"])
				require.NotContains(t, line, "stacktrace")
			} else if test.err != nil {
				require.Equal(t, test.err.Error(), line["error"])
				require.Contains(t, line, "stacktrace")
			}
		})
	}
}

func TestQuietKeepsTheCaller(t *testing.T) {
	for _, err := range []error{errors.New("connection refused"), ErrBeingDeleted} {
		out := &bytes.Buffer{}
		Quiet(zap.New(zap.WriteTo(out), zap.RawZapOpts(uberzap.AddCaller()))).Error(err, "Reconciler error")
		require.Contains(t, out.String(), `"caller":"logging/quiet_test.go:`, "not quiet.go")
	}
}
