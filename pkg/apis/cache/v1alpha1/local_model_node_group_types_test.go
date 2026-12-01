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

package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEvicts(t *testing.T) {
	tests := map[string]struct {
		eviction *LocalModelEviction
		want     bool
	}{
		"left out, the default": {want: true},
		"empty, the default":    {eviction: &LocalModelEviction{}, want: true},
		"None":                  {eviction: &LocalModelEviction{Policy: EvictionPolicyNone}},
		"an unknown policy":     {eviction: &LocalModelEviction{Policy: "none"}},
		"LeastRecentlyUsed":     {eviction: &LocalModelEviction{Policy: EvictionPolicyLeastRecentlyUsed}, want: true},
		"LeastFrequentlyUsed": {
			eviction: &LocalModelEviction{Policy: EvictionPolicyLeastFrequentlyUsed}, want: true,
		},
		"OldestFirst":  {eviction: &LocalModelEviction{Policy: EvictionPolicyOldestFirst}, want: true},
		"LargestFirst": {eviction: &LocalModelEviction{Policy: EvictionPolicyLargestFirst}, want: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			spec := LocalModelNodeGroupSpec{Eviction: tc.eviction}
			require.Equal(t, tc.want, spec.Evicts())
		})
	}
}

func TestGetEvictionPolicy(t *testing.T) {
	require.Equal(t, EvictionPolicyLeastRecentlyUsed, (&LocalModelNodeGroupSpec{}).GetEvictionPolicy(), "a client that does not apply the API defaults")
	require.Equal(t, EvictionPolicyLeastRecentlyUsed, (&LocalModelNodeGroupSpec{Eviction: &LocalModelEviction{}}).GetEvictionPolicy())
	require.Equal(t, EvictionPolicyNone, (&LocalModelNodeGroupSpec{Eviction: &LocalModelEviction{Policy: EvictionPolicyNone}}).GetEvictionPolicy())
}
