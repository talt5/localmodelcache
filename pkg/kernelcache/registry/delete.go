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

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	ociremote "github.com/sigstore/cosign/v3/pkg/oci/remote"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

// permanentError is a delete that cannot succeed when it is tried again.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// PermanentDeleteError marks an error of deleting an image as one that trying again does not
// fix, as IsPermanentDeleteError tells.
func PermanentDeleteError(err error) error {
	return &permanentError{err}
}

// DeleteControllerImage deletes an image that the controller pushed, and its signature, with the
// controller's own access to the configured registry. It refuses an image of another registry.
func DeleteControllerImage(ctx context.Context, reader client.Reader, namespace string, config kernelcacheconfig.KernelCacheRegistryConfig, imageRef string) error {
	if config.Endpoint == "" {
		return &permanentError{errors.New("no kernel cache registry endpoint is configured")}
	}
	if _, err := imageWithinEndpoint(config, imageRef); err != nil {
		return &permanentError{err}
	}
	access, err := NewControllerRegistryAccess(ctx, reader, namespace, config, imageRef)
	if err != nil {
		err = fmt.Errorf("connect to the registry of image %s: %w", imageRef, err)
		// The CA of the registry is gone with the namespace, where nobody can create it again.
		if apierrors.IsNotFound(err) {
			return &permanentError{err}
		}
		return err
	}
	return DeleteImage(ctx, access, imageRef)
}

// DeleteImage deletes an image from its registry by digest, after the cosign signature that
// the controller attached to it. The signature goes first, so that none is left without its
// image. Content that is already gone counts as deleted. It tries once: the caller retries.
func DeleteImage(ctx context.Context, access RegistryAccess, imageRef string) error {
	nameOptions := []name.Option{}
	if access.Insecure {
		nameOptions = append(nameOptions, name.Insecure)
	}
	image, err := name.NewDigest(imageRef, nameOptions...)
	if err != nil {
		return &permanentError{fmt.Errorf("parse image reference %q: %w", imageRef, err)}
	}
	options := []remote.Option{remote.WithContext(ctx), remote.WithRetryBackoff(remote.Backoff{Steps: 1})}
	if access.Authenticator != nil {
		options = append(options, remote.WithAuth(access.Authenticator))
	} else {
		options = append(options, remote.WithAuthFromKeychain(authn.DefaultKeychain))
	}
	if access.Transport != nil {
		options = append(options, remote.WithTransport(access.Transport))
	}

	signature, err := ociremote.SignatureTag(image, ociremote.WithRemoteOptions(options...))
	if err != nil {
		return &permanentError{fmt.Errorf("name the signature of image %s: %w", imageRef, err)}
	}
	if err := deleteTag(signature, options); err != nil {
		return fmt.Errorf("delete the signature %s of image %s: %w", signature, imageRef, err)
	}
	if err := ignoreNotFound(remote.Delete(image, options...)); err != nil {
		return fmt.Errorf("delete image %s: %w", imageRef, err)
	}
	return nil
}

// deleteTag deletes the manifest that a tag points to, if the tag exists.
func deleteTag(tag name.Tag, options []remote.Option) error {
	descriptor, err := remote.Head(tag, options...)
	if err != nil {
		return ignoreNotFound(err)
	}
	return ignoreNotFound(remote.Delete(tag.Context().Digest(descriptor.Digest.String()), options...))
}

func ignoreNotFound(err error) error {
	var registryErr *transport.Error
	if errors.As(err, &registryErr) && registryErr.StatusCode == http.StatusNotFound {
		return nil
	}
	return err
}

// IsPermanentDeleteError reports whether an error of DeleteImage comes from a request that the
// registry refused, or that cannot be made, so that trying again does not help. A registry that
// cannot be reached, or that fails or limits the request, may succeed later.
func IsPermanentDeleteError(err error) bool {
	var permanent *permanentError
	if errors.As(err, &permanent) {
		return true
	}
	var registryErr *transport.Error
	if !errors.As(err, &registryErr) {
		return false
	}
	switch registryErr.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusMethodNotAllowed:
		return true
	default:
		return false
	}
}
