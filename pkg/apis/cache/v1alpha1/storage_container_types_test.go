/*
Copyright 2023 The KServe Authors.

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

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestStorageContainerSpec_IsStorageUriSupported(t *testing.T) {
	g := gomega.NewGomegaWithT(t)
	customSpec := StorageContainerSpec{
		Container: corev1.Container{
			Image: "localmodelcache/custom:latest",
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("200Mi"),
				},
			},
		},
		SupportedUriFormats: []SupportedUriFormat{{Prefix: "custom://"}},
	}
	s3AzureSpec := StorageContainerSpec{
		Container: corev1.Container{
			Image: "localmodelcache/storage-initializer:latest",
			Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("200Mi"),
				},
			},
		},
		SupportedUriFormats: []SupportedUriFormat{{Prefix: "s3://"}, {Regex: "https://(.+?).blob.core.windows.net/(.+)"}},
	}
	cases := []struct {
		name       string
		spec       StorageContainerSpec
		storageUri string
		supported  bool
	}{
		{
			name:       "custom spec supports custom protocol",
			spec:       customSpec,
			storageUri: "custom://abc.com/model.pt",
			supported:  true,
		},
		{
			name:       "s3Azure spec supports Azure",
			spec:       s3AzureSpec,
			storageUri: "https://account.blob.core.windows.net/myblob",
			supported:  true,
		},
		{
			name:       "custom spec does not support Azure",
			spec:       customSpec,
			storageUri: "https://account.blob.core.windows.net/myblob",
			supported:  false,
		},
		{
			name:       "s3Azure spec supports s3",
			spec:       s3AzureSpec,
			storageUri: "s3://mybucket/mykey",
			supported:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			supported, err := tc.spec.IsStorageUriSupported(tc.storageUri)
			g.Expect(err).ToNot(gomega.HaveOccurred())
			g.Expect(supported).To(gomega.Equal(tc.supported))
		})
	}
}

func TestStorageContainerSpec_MatchUri(t *testing.T) {
	spec := StorageContainerSpec{SupportedUriFormats: []SupportedUriFormat{
		{Prefix: "s5-cmd://", TargetPrefix: "s3://", ServiceAccountName: "s5"},
		{Prefix: "s5", ServiceAccountName: "second"},
		{Prefix: "s3://"},
		{Regex: "^https://(.+?).blob.core.windows.net/(.+)"},
	}}
	cases := map[string]struct {
		uri, resolved, serviceAccount string
		matched                       bool
	}{
		"alias is resolved":           {uri: "s5-cmd://bucket/model", resolved: "s3://bucket/model", serviceAccount: "s5", matched: true},
		"the first matching wins":     {uri: "s5://bucket/model", resolved: "s5://bucket/model", serviceAccount: "second", matched: true},
		"prefix without target":       {uri: "s3://bucket/model", resolved: "s3://bucket/model", matched: true},
		"regex is never rewritten":    {uri: "https://a.blob.core.windows.net/m", resolved: "https://a.blob.core.windows.net/m", matched: true},
		"no match":                    {uri: "hf://org/model"},
		"target is not a match":       {uri: "gs://s5-cmd://x"},
		"target only replaces prefix": {uri: "s5-cmd://s5-cmd://x", resolved: "s3://s5-cmd://x", serviceAccount: "s5", matched: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			format, matched, err := spec.MatchUri(tc.uri)
			if err != nil {
				t.Fatal(err)
			}
			if matched != tc.matched {
				t.Fatalf("MatchUri(%q) matched = %v, want %v", tc.uri, matched, tc.matched)
			}
			if !matched {
				if format != nil {
					t.Fatalf("MatchUri(%q) = %+v without a match", tc.uri, format)
				}
				return
			}
			if got := format.Resolve(tc.uri); got != tc.resolved {
				t.Fatalf("Resolve(%q) = %q, want %q", tc.uri, got, tc.resolved)
			}
			if format.ServiceAccountName != tc.serviceAccount {
				t.Fatalf("MatchUri(%q) service account = %q, want %q", tc.uri, format.ServiceAccountName, tc.serviceAccount)
			}
		})
	}
}

func TestStorageContainerSpec_MatchUriOnlyBadRegex(t *testing.T) {
	spec := StorageContainerSpec{SupportedUriFormats: []SupportedUriFormat{{Regex: "("}}}
	if _, _, err := spec.MatchUri("s3://x"); err == nil {
		t.Fatal("MatchUri() with an invalid regex returned no error")
	}
}

func TestStorageContainerSpec_MatchUriSkipsInvalidRegex(t *testing.T) {
	spec := StorageContainerSpec{SupportedUriFormats: []SupportedUriFormat{
		{Regex: "^s3://(unclosed"},
		{Prefix: "s3://", TargetPrefix: "gs://"},
	}}
	format, matched, err := spec.MatchUri("s3://bucket/model")
	if err == nil {
		t.Fatal("MatchUri() reported no error for the invalid regex")
	}
	if !matched || format.TargetPrefix != "gs://" {
		t.Fatalf("MatchUri() = %+v, %v, want the valid entry after the invalid one", format, matched)
	}
	if _, matched, err := spec.MatchUri("hf://org/model"); matched || err == nil {
		t.Fatalf("MatchUri() of another URI = %v, %v, want no match and the regex error", matched, err)
	}
}
