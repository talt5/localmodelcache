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

// Package logging has what the log of all binaries shares.
package logging

import (
	"errors"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// ErrBeingDeleted is the error of a reconciler that waits until an object that is being deleted is gone.
var ErrBeingDeleted = errors.New("is being deleted")

// Quiet returns a logger that logs errors of normal operation as information, without a stack trace.
// A reconciler returns them so that it is called again, and controller-runtime logs every error that a
// reconciler returns.
func Quiet(logger logr.Logger) logr.Logger {
	return logger.WithSink(quietSink{logger.GetSink()})
}

// expected reports whether an error is part of normal operation: somebody else changed an object since it
// was read, or an object or its namespace is being deleted. Of joined errors, all have to be.
func expected(err error) bool {
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		parts := joined.Unwrap()
		return len(parts) > 0 && !slices.ContainsFunc(parts, func(part error) bool { return !expected(part) })
	}
	return apierrors.IsConflict(err) || apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause) || errors.Is(err, ErrBeingDeleted)
}

type quietSink struct{ logr.LogSink }

func (s quietSink) Error(err error, message string, keysAndValues ...any) {
	// The caller of the log is one function further away.
	sink := s.LogSink
	if deeper, ok := sink.(logr.CallDepthLogSink); ok {
		sink = deeper.WithCallDepth(1)
	}
	if !expected(err) {
		sink.Error(err, message, keysAndValues...)
		return
	}
	if sink.Enabled(0) {
		sink.Info(0, message, append(slices.Clone(keysAndValues), "reason", err.Error())...)
	}
}

func (s quietSink) WithValues(keysAndValues ...any) logr.LogSink {
	return quietSink{s.LogSink.WithValues(keysAndValues...)}
}

func (s quietSink) WithName(name string) logr.LogSink {
	return quietSink{s.LogSink.WithName(name)}
}

func (s quietSink) WithCallDepth(depth int) logr.LogSink {
	if deeper, ok := s.LogSink.(logr.CallDepthLogSink); ok {
		return quietSink{deeper.WithCallDepth(depth)}
	}
	return s
}
