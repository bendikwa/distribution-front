package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxRegistryResponse     = 2 << 20
	maxCatalogPages         = 100
	maxCatalogRepositories  = 10000
	maxTagPages             = 100
	maxRepositoryTags       = 10000
	maxConcurrentTagChecks  = 8
	maxIndexManifests       = 128
	maxRepositoryNameLength = 255
)

const manifestAccept = "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json"

var (
	repositoryPattern = regexp.MustCompile(`^[a-z0-9]+(?:[._-]+[a-z0-9]+)*(?:/[a-z0-9]+(?:[._-]+[a-z0-9]+)*)*$`)
	tagPattern        = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	digestPattern     = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

type registryClient struct {
	base     *url.URL
	http     *http.Client
	pageSize int
}

type registryError struct {
	statusCode int
}

func (e *registryError) Error() string {
	return fmt.Sprintf("registry returned HTTP %d", e.statusCode)
}

func validRepository(name string) bool {
	return len(name) <= maxRepositoryNameLength && repositoryPattern.MatchString(name)
}

type catalogResponse struct {
	Repositories []string `json:"repositories"`
}

type tagsResponse struct {
	Tags []string `json:"tags"`
}

type tagGroup struct {
	Digest  string
	Tags    []string
	Created string
}

type descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Platform    platform          `json:"platform"`
	Annotations map[string]string `json:"annotations"`
}

type platform struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Variant      string `json:"variant"`
}

type manifestResponse struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Config        descriptor   `json:"config"`
	Manifests     []descriptor `json:"manifests"`
}

type imageConfig struct {
	Created      string `json:"created"`
	Author       string `json:"author"`
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Config       struct {
		Labels map[string]string `json:"Labels"`
	} `json:"config"`
}

type imageDetails struct {
	Digest       string
	MediaType    string
	IsIndex      bool
	Platforms    []imagePlatform
	Attestations []attestationDetails
}

type imagePlatform struct {
	Architecture        string
	OS                  string
	Variant             string
	ManifestDigest      string
	ManifestMediaType   string
	ManifestSize        int64
	ConfigDigest        string
	ConfigSize          int64
	Created             string
	Author              string
	Labels              []label
	MetadataUnavailable bool
}

type attestationDetails struct {
	Digest      string
	MediaType   string
	Size        int64
	Annotations []label
}

type label struct {
	Name  string
	Value string
}

func newRegistry(rawURL string, timeout time.Duration, pageSize int) (*registryClient, error) {
	base, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse URL: %w", err)
	}
	if (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, errors.New("URL must have an http or https scheme and a host")
	}
	if base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, errors.New("URL must not contain credentials, a query, or a fragment")
	}
	for _, segment := range strings.Split(base.Path, "/") {
		if segment == "." || segment == ".." {
			return nil, errors.New("URL path must not contain dot segments")
		}
	}
	if timeout <= 0 {
		return nil, errors.New("timeout must be positive")
	}
	if pageSize < 1 || pageSize > 1000 {
		return nil, errors.New("page size must be from 1 to 1000")
	}

	base.Path = strings.TrimRight(base.Path, "/")
	base.RawPath = ""
	return &registryClient{
		base:     base,
		pageSize: pageSize,
		http: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (c *registryClient) catalog(ctx context.Context) ([]string, error) {
	repositories := make([]string, 0)
	last := ""
	for page := 0; page < maxCatalogPages; page++ {
		query := url.Values{"n": {fmt.Sprint(c.pageSize)}}
		if last != "" {
			query.Set("last", last)
		}
		var response catalogResponse
		headers, err := c.getJSONWithHeaders(ctx, "/v2/_catalog", query, "", &response)
		if err != nil {
			return nil, err
		}
		if len(response.Repositories) == 0 {
			if hasNextPage(headers) {
				return nil, errors.New("registry returned an empty catalog page with a next-page link")
			}
			return repositories, nil
		}
		for _, repository := range response.Repositories {
			if !validRepository(repository) {
				return nil, errors.New("registry returned an invalid repository name")
			}
			if repository <= last {
				return nil, errors.New("registry returned repositories out of order")
			}
			repositories = append(repositories, repository)
			if len(repositories) > maxCatalogRepositories {
				return nil, errors.New("registry catalog exceeds the 10000-repository safety limit")
			}
			last = repository
		}
		hasNext := hasNextPage(headers)
		if !hasNext {
			return repositories, nil
		}
		if len(repositories) >= maxCatalogRepositories {
			return nil, errors.New("registry catalog cannot be fully listed within the 10000-repository safety limit")
		}
	}
	return nil, errors.New("registry catalog cannot be fully listed within the 100-page safety limit")
}

func (c *registryClient) tags(ctx context.Context, repository string) ([]string, error) {
	if !validRepository(repository) {
		return nil, errors.New("invalid repository name")
	}
	tags := make([]string, 0)
	last := ""
	for page := 0; page < maxTagPages; page++ {
		query := url.Values{"n": {fmt.Sprint(c.pageSize)}}
		if last != "" {
			query.Set("last", last)
		}
		var response tagsResponse
		headers, err := c.getJSONWithHeaders(ctx, "/v2/"+repository+"/tags/list", query, "", &response)
		if err != nil {
			return nil, err
		}
		if len(response.Tags) == 0 {
			if hasNextPage(headers) {
				return nil, errors.New("registry returned an empty tag page with a next-page link")
			}
			return tags, nil
		}
		sort.Strings(response.Tags)
		for _, tag := range response.Tags {
			if !tagPattern.MatchString(tag) {
				return nil, errors.New("registry returned an invalid tag")
			}
			if tag <= last {
				return nil, errors.New("registry returned tags out of order or more than once")
			}
			tags = append(tags, tag)
			if len(tags) > maxRepositoryTags {
				return nil, errors.New("registry tag list exceeds the 10000-tag safety limit")
			}
			last = tag
		}
		hasNext := hasNextPage(headers)
		if !hasNext {
			return tags, nil
		}
		if len(tags) >= maxRepositoryTags {
			return nil, errors.New("registry tag list cannot be fully read within the 10000-tag safety limit")
		}
	}
	return nil, errors.New("registry tag list cannot be fully read within the 100-page safety limit")
}

func hasNextPage(headers http.Header) bool {
	for _, header := range headers.Values("Link") {
		for _, link := range strings.Split(header, ",") {
			parameters := strings.Split(link, ";")
			for _, parameter := range parameters[1:] {
				key, value, ok := strings.Cut(strings.TrimSpace(parameter), "=")
				if !ok || !strings.EqualFold(key, "rel") {
					continue
				}
				for _, relation := range strings.Fields(strings.Trim(strings.TrimSpace(value), `"`)) {
					if strings.EqualFold(relation, "next") {
						return true
					}
				}
			}
		}
	}
	return false
}

func (c *registryClient) tagsForDigest(ctx context.Context, repository, digest string) ([]string, error) {
	if !validRepository(repository) || !digestPattern.MatchString(digest) {
		return nil, errors.New("invalid repository name or manifest digest")
	}
	tags, err := c.tags(ctx, repository)
	if err != nil {
		return nil, err
	}
	digests, err := parallelResolve(ctx, tags, func(ctx context.Context, tag string) (string, error) {
		return c.manifestDigest(ctx, repository, tag)
	})
	if err != nil {
		return nil, fmt.Errorf("resolve tags for manifest: %w", err)
	}

	matching := make([]string, 0)
	for i, tag := range tags {
		if digests[i] == digest {
			matching = append(matching, tag)
		}
	}
	sort.Strings(matching)
	return matching, nil
}

func (c *registryClient) tagGroups(ctx context.Context, repository string) ([]tagGroup, error) {
	tags, err := c.tags(ctx, repository)
	if err != nil {
		return nil, err
	}
	if len(tags) == 0 {
		return []tagGroup{}, nil
	}

	digests, err := parallelResolve(ctx, tags, func(ctx context.Context, tag string) (string, error) {
		return c.manifestDigest(ctx, repository, tag)
	})
	if err != nil {
		return nil, fmt.Errorf("group image tags: %w", err)
	}
	groupByDigest := make(map[string][]string)
	for i, tag := range tags {
		groupByDigest[digests[i]] = append(groupByDigest[digests[i]], tag)
	}

	groups := make([]tagGroup, 0, len(groupByDigest))
	for digest, groupedTags := range groupByDigest {
		sort.Strings(groupedTags)
		groups = append(groups, tagGroup{Digest: digest, Tags: groupedTags})
	}
	sort.Slice(groups, func(i, j int) bool {
		return groups[i].Digest < groups[j].Digest
	})
	groupDigests := make([]string, len(groups))
	for i, group := range groups {
		groupDigests[i] = group.Digest
	}
	created, err := parallelResolve(ctx, groupDigests, func(ctx context.Context, digest string) (string, error) {
		return c.imageCreated(ctx, repository, digest)
	})
	if err != nil {
		return nil, fmt.Errorf("resolve image creation times: %w", err)
	}
	for i := range groups {
		groups[i].Created = created[i]
	}
	sort.Slice(groups, func(i, j int) bool {
		left, leftErr := time.Parse(time.RFC3339Nano, groups[i].Created)
		right, rightErr := time.Parse(time.RFC3339Nano, groups[j].Created)
		if leftErr == nil && rightErr == nil && !left.Equal(right) {
			return left.After(right)
		}
		if (leftErr == nil) != (rightErr == nil) {
			return leftErr == nil
		}
		return groups[i].Digest < groups[j].Digest
	})
	return groups, nil
}

func parallelResolve(ctx context.Context, inputs []string, resolve func(context.Context, string) (string, error)) ([]string, error) {
	type jobResult struct {
		index int
		value string
		err   error
	}
	if len(inputs) == 0 {
		return []string{}, nil
	}

	jobs := make(chan int)
	results := make(chan jobResult, len(inputs))
	var workers sync.WaitGroup
	for range min(maxConcurrentTagChecks, len(inputs)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range jobs {
				value, err := resolve(ctx, inputs[index])
				results <- jobResult{index: index, value: value, err: err}
			}
		}()
	}

dispatch:
	for index := range inputs {
		select {
		case jobs <- index:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(jobs)
	workers.Wait()
	close(results)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	values := make([]string, len(inputs))
	for result := range results {
		if result.err != nil {
			return nil, fmt.Errorf("resolve %q: %w", inputs[result.index], result.err)
		}
		values[result.index] = result.value
	}
	return values, nil
}

func (c *registryClient) manifestDigest(ctx context.Context, repository, tag string) (string, error) {
	requestURL := *c.base
	requestURL.Path = strings.TrimRight(c.base.Path, "/") + "/v2/" + repository + "/manifests/" + tag
	requestURL.RawPath = ""
	requestURL.RawQuery = ""

	request, err := http.NewRequestWithContext(ctx, http.MethodHead, requestURL.String(), nil)
	if err != nil {
		return "", fmt.Errorf("create manifest request: %w", err)
	}
	request.Header.Set("Accept", manifestAccept)
	response, err := c.http.Do(request)
	if err != nil {
		return "", fmt.Errorf("request manifest: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return "", &registryError{statusCode: response.StatusCode}
	}
	digest := response.Header.Get("Docker-Content-Digest")
	if !digestPattern.MatchString(digest) {
		return "", errors.New("registry returned a missing or invalid manifest digest")
	}
	return digest, nil
}

func (c *registryClient) deleteManifest(ctx context.Context, repository, digest string) error {
	if !validRepository(repository) || !digestPattern.MatchString(digest) {
		return errors.New("invalid repository name or manifest digest")
	}
	requestURL := *c.base
	requestURL.Path = strings.TrimRight(c.base.Path, "/") + "/v2/" + repository + "/manifests/" + digest
	requestURL.RawPath = ""
	requestURL.RawQuery = ""

	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, requestURL.String(), nil)
	if err != nil {
		return fmt.Errorf("create manifest delete request: %w", err)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("delete registry manifest: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return &registryError{statusCode: response.StatusCode}
	}
	if _, err := io.Copy(io.Discard, io.LimitReader(response.Body, maxRegistryResponse)); err != nil {
		return fmt.Errorf("read registry delete response: %w", err)
	}
	return nil
}

func (c *registryClient) manifestWithDigest(ctx context.Context, repository, reference string) (manifestResponse, string, error) {
	var manifest manifestResponse
	headers, err := c.getJSONWithHeaders(ctx, "/v2/"+repository+"/manifests/"+reference, nil, manifestAccept, &manifest)
	if err != nil {
		return manifestResponse{}, "", err
	}
	digest := headers.Get("Docker-Content-Digest")
	if !digestPattern.MatchString(digest) {
		digest = ""
	}
	return manifest, digest, nil
}

func (c *registryClient) imageCreated(ctx context.Context, repository, digest string) (string, error) {
	if !validRepository(repository) || !digestPattern.MatchString(digest) {
		return "", errors.New("invalid repository name or manifest digest")
	}
	manifest, _, err := c.manifestWithDigest(ctx, repository, digest)
	if err != nil {
		if isRegistryNotFound(err) {
			return "", nil
		}
		return "", err
	}
	if len(manifest.Manifests) == 0 {
		created, err := c.configCreated(ctx, repository, manifest.Config.Digest)
		if isRegistryNotFound(err) {
			return "", nil
		}
		return created, err
	}
	if len(manifest.Manifests) > maxIndexManifests {
		return "", fmt.Errorf("image index exceeds the %d-platform safety limit", maxIndexManifests)
	}

	created := ""
	var newest time.Time
	for _, descriptor := range manifest.Manifests {
		if !digestPattern.MatchString(descriptor.Digest) {
			return "", errors.New("registry returned an invalid platform manifest digest")
		}
		platformManifest, _, err := c.manifestWithDigest(ctx, repository, descriptor.Digest)
		if err != nil {
			if isRegistryNotFound(err) {
				return "", nil
			}
			return "", err
		}
		if len(platformManifest.Manifests) != 0 {
			return "", errors.New("registry returned a nested image index")
		}
		platformCreated, err := c.configCreated(ctx, repository, platformManifest.Config.Digest)
		if err != nil {
			if isRegistryNotFound(err) {
				return "", nil
			}
			return "", err
		}
		parsed, err := time.Parse(time.RFC3339Nano, platformCreated)
		if err == nil && (created == "" || parsed.After(newest)) {
			created = platformCreated
			newest = parsed
		}
	}
	return created, nil
}

func isRegistryNotFound(err error) bool {
	var registryErr *registryError
	return errors.As(err, &registryErr) && registryErr.statusCode == http.StatusNotFound
}

func (c *registryClient) configCreated(ctx context.Context, repository, digest string) (string, error) {
	if !digestPattern.MatchString(digest) {
		return "", errors.New("registry returned an invalid image configuration digest")
	}
	var config struct {
		Created string `json:"created"`
	}
	if err := c.getJSON(ctx, "/v2/"+repository+"/blobs/"+digest, nil, "", &config); err != nil {
		return "", err
	}
	return config.Created, nil
}

func (c *registryClient) image(ctx context.Context, repository, tag string) (imageDetails, error) {
	if !validRepository(repository) || !tagPattern.MatchString(tag) {
		return imageDetails{}, errors.New("invalid repository name or tag")
	}
	manifest, digest, err := c.manifestWithDigest(ctx, repository, tag)
	if err != nil {
		return imageDetails{}, err
	}

	details := imageDetails{Digest: digest, MediaType: manifest.MediaType}
	if len(manifest.Manifests) > 0 {
		details.IsIndex = true
		if len(manifest.Manifests) > maxIndexManifests {
			return imageDetails{}, fmt.Errorf("image index exceeds the %d-descriptor safety limit", maxIndexManifests)
		}
		platformDescriptors := make([]descriptor, 0, len(manifest.Manifests))
		for _, item := range manifest.Manifests {
			if item.Annotations["vnd.docker.reference.type"] == "attestation-manifest" {
				if !digestPattern.MatchString(item.Digest) {
					return imageDetails{}, errors.New("registry returned an invalid attestation digest")
				}
				details.Attestations = append(details.Attestations, attestationDetails{
					Digest:      item.Digest,
					MediaType:   item.MediaType,
					Size:        item.Size,
					Annotations: sortedAnnotations(item.Annotations),
				})
				continue
			}
			if item.Platform.OS == "" || item.Platform.Architecture == "" ||
				item.Platform.OS == "unknown" || item.Platform.Architecture == "unknown" {
				continue
			}
			platformDescriptors = append(platformDescriptors, item)
		}
		details.Platforms, err = c.platformDetails(ctx, repository, platformDescriptors)
		if err != nil {
			return imageDetails{}, err
		}
		return details, nil
	}

	if !digestPattern.MatchString(manifest.Config.Digest) {
		return imageDetails{}, errors.New("registry returned an invalid image configuration digest")
	}
	var config imageConfig
	if err := c.getJSON(ctx, "/v2/"+repository+"/blobs/"+manifest.Config.Digest, nil, "", &config); err != nil {
		return imageDetails{}, err
	}
	details.Platforms = []imagePlatform{{
		OS:           config.OS,
		Architecture: config.Architecture,
		ConfigDigest: manifest.Config.Digest,
		ConfigSize:   manifest.Config.Size,
		Created:      config.Created,
		Author:       config.Author,
		Labels:       labelsFromMap(config.Config.Labels),
	}}
	return details, nil
}

func (c *registryClient) platformDetails(ctx context.Context, repository string, descriptors []descriptor) ([]imagePlatform, error) {
	platforms := make([]imagePlatform, len(descriptors))
	errs := make([]error, len(descriptors))
	semaphore := make(chan struct{}, maxConcurrentTagChecks)
	var workers sync.WaitGroup

dispatch:
	for index, item := range descriptors {
		select {
		case semaphore <- struct{}{}:
		case <-ctx.Done():
			break dispatch
		}
		workers.Add(1)
		go func(index int, item descriptor) {
			defer workers.Done()
			defer func() { <-semaphore }()
			platforms[index], errs[index] = c.platformDetailsForDescriptor(ctx, repository, item)
		}(index, item)
	}
	workers.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return platforms, nil
}

func (c *registryClient) platformDetailsForDescriptor(ctx context.Context, repository string, item descriptor) (imagePlatform, error) {
	details := imagePlatform{
		OS:                item.Platform.OS,
		Architecture:      item.Platform.Architecture,
		Variant:           item.Platform.Variant,
		ManifestDigest:    item.Digest,
		ManifestMediaType: item.MediaType,
		ManifestSize:      item.Size,
	}
	if !digestPattern.MatchString(item.Digest) {
		return imagePlatform{}, errors.New("registry returned an invalid platform manifest digest")
	}

	manifest, _, err := c.manifestWithDigest(ctx, repository, item.Digest)
	if err != nil {
		if isRegistryNotFound(err) {
			details.MetadataUnavailable = true
			return details, nil
		}
		return imagePlatform{}, err
	}
	if len(manifest.Manifests) != 0 {
		return imagePlatform{}, errors.New("registry returned a nested platform index")
	}
	if !digestPattern.MatchString(manifest.Config.Digest) {
		return imagePlatform{}, errors.New("registry returned an invalid platform configuration digest")
	}

	var config imageConfig
	if err := c.getJSON(ctx, "/v2/"+repository+"/blobs/"+manifest.Config.Digest, nil, "", &config); err != nil {
		if isRegistryNotFound(err) {
			details.MetadataUnavailable = true
			return details, nil
		}
		return imagePlatform{}, err
	}
	details.ConfigDigest = manifest.Config.Digest
	details.ConfigSize = manifest.Config.Size
	details.Created = config.Created
	details.Author = config.Author
	details.Labels = labelsFromMap(config.Config.Labels)
	return details, nil
}

func labelsFromMap(values map[string]string) []label {
	labels := make([]label, 0, len(values))
	for name, value := range values {
		labels = append(labels, label{Name: name, Value: value})
	}
	sortLabels(labels)
	return labels
}

func sortedAnnotations(values map[string]string) []label {
	return labelsFromMap(values)
}

func (c *registryClient) getJSON(ctx context.Context, endpoint string, query url.Values, accept string, result interface{}) error {
	_, err := c.getJSONWithHeaders(ctx, endpoint, query, accept, result)
	return err
}

func (c *registryClient) getJSONWithHeaders(ctx context.Context, endpoint string, query url.Values, accept string, result interface{}) (http.Header, error) {
	requestURL := *c.base
	requestURL.Path = strings.TrimRight(c.base.Path, "/") + endpoint
	requestURL.RawPath = ""
	requestURL.RawQuery = query.Encode()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("create registry request: %w", err)
	}
	if accept != "" {
		request.Header.Set("Accept", accept)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, fmt.Errorf("request registry: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, &registryError{statusCode: response.StatusCode}
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, maxRegistryResponse+1))
	if err != nil {
		return nil, fmt.Errorf("read registry response: %w", err)
	}
	if len(body) > maxRegistryResponse {
		return nil, errors.New("registry response exceeds the 2 MiB safety limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(result); err != nil {
		return nil, fmt.Errorf("decode registry response: %w", err)
	}
	if err := decoder.Decode(new(interface{})); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("registry returned multiple JSON values")
		}
		return nil, fmt.Errorf("decode registry response: %w", err)
	}
	return response.Header.Clone(), nil
}
