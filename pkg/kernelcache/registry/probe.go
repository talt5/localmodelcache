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

package registry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

const (
	defaultProbeTimeout = 3 * time.Second
	defaultProbeTTL     = 10 * time.Second
)

// ErrImageNotFound is the error of Probe.Check for an image that its registry does not have.
var ErrImageNotFound = errors.New("the registry does not have the image")

// Probe tells whether the kubelet can get a cache image from its registry. Before a Pod with a cache
// volume starts, the kubelet pulls the image or checks the Pod's pull credentials with the registry,
// even on a node that has the image. Without the registry or the image such a Pod waits in
// ImagePullBackOff, so the webhook leaves the cache out instead. Answers, including failures, are
// reused for a while to spare the registry and the admission time.
type Probe struct {
	// Timeout bounds one check. Zero means three seconds.
	Timeout time.Duration
	// TTL is how long an answer is reused. Zero means ten seconds.
	TTL time.Duration

	mu      sync.Mutex
	answers map[string]probeAnswer
}

type probeAnswer struct {
	err error
	at  time.Time
}

// Check returns an error when the registry of an image does not answer or fails, and one that is
// ErrImageNotFound when it answers that it does not have the image. Any other answer counts as good:
// the registry may ask for credentials that only the kubelet has.
func (p *Probe) Check(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	cfg kernelcacheconfig.KernelCacheRegistryConfig,
	imageReference string,
) error {
	// The registry CA comes from the workload namespace.
	key := namespace + "/" + imageReference
	p.mu.Lock()
	answer, found := p.answers[key]
	p.mu.Unlock()
	if found && time.Since(answer.at) < p.ttl() {
		return answer.err
	}

	err := p.probe(ctx, reader, namespace, cfg, imageReference)
	p.mu.Lock()
	defer p.mu.Unlock()
	for other, old := range p.answers {
		if time.Since(old.at) >= p.ttl() {
			delete(p.answers, other)
		}
	}
	if p.answers == nil {
		p.answers = map[string]probeAnswer{}
	}
	p.answers[key] = probeAnswer{err: err, at: time.Now()}
	return err
}

func (p *Probe) probe(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	cfg kernelcacheconfig.KernelCacheRegistryConfig,
	imageReference string,
) error {
	nameOptions := []name.Option{}
	if cfg.Insecure {
		nameOptions = append(nameOptions, name.Insecure)
	}
	image, err := name.ParseReference(imageReference, nameOptions...)
	if err != nil {
		return fmt.Errorf("parse cache image %q: %w", imageReference, err)
	}
	registryTransport, err := NewTransport(ctx, reader, namespace, cfg)
	if err != nil {
		return err
	}
	// Like a container runtime, try plain HTTP only for a registry configured as insecure. The
	// registry client also tries it for private addresses.
	if !cfg.Insecure {
		registryTransport = httpsOnly{registryTransport}
	}
	// The controller has no credentials for the registry of a cache that somebody made by hand. Some
	// registries hide an image from a client without them behind the answer that it does not exist.
	authenticator, authErr := NewControllerServiceAccountAuthenticator(cfg, imageReference)
	knowsImages := authErr == nil && checkWithinEndpoint(cfg, imageReference) == nil

	ctx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()
	options := []remote.Option{remote.WithContext(ctx), remote.WithTransport(registryTransport), remote.WithRetryBackoff(remote.Backoff{Steps: 1})}
	if authenticator != nil {
		options = append(options, remote.WithAuth(authenticator))
	} else {
		options = append(options, remote.WithAuthFromKeychain(authn.DefaultKeychain))
	}
	_, err = remote.Head(image, options...)
	if err == nil {
		return nil
	}
	host := image.Context().RegistryStr()
	var refusal *transport.Error
	var noAnswer *url.Error
	switch {
	case errors.As(err, &refusal) && refusal.StatusCode >= http.StatusInternalServerError:
		return fmt.Errorf("registry %s fails: %w", host, err)
	case errors.As(err, &refusal) && refusal.StatusCode == http.StatusNotFound && knowsImages:
		return fmt.Errorf("%w %s", ErrImageNotFound, imageReference)
	case errors.As(err, &noAnswer):
		return fmt.Errorf("registry %s is unreachable: %w", host, err)
	default:
		return nil
	}
}

// httpsOnly refuses requests over plain HTTP.
type httpsOnly struct{ http.RoundTripper }

func (t httpsOnly) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" {
		return nil, errors.New("plain HTTP is only used for a registry with registry.insecure")
	}
	return t.RoundTripper.RoundTrip(request)
}

func (p *Probe) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return defaultProbeTimeout
}

func (p *Probe) ttl() time.Duration {
	if p.TTL > 0 {
		return p.TTL
	}
	return defaultProbeTTL
}
