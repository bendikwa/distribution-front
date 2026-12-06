package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

var errUnknownBrowsePath = errors.New("unknown browse path")

type pageError struct {
	Title   string
	Message string
}

type browsePage struct {
	Repositories      []string
	Repository        string
	TagGroups         []tagGroup
	Tag               string
	Image             imageDetails
	HasImage          bool
	DeleteEnabled     bool
	DeleteTags        []string
	DeleteUnavailable bool
}

type deleteConfirmationPage struct {
	Repository string
	Tag        string
	Digest     string
	Tags       []string
}

func repositoryURL(repository string) string {
	segments := strings.Split(repository, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return "/repositories/" + strings.Join(segments, "/")
}

func tagURL(repository, tag string) string {
	return repositoryURL(repository) + "/@tag/" + url.PathEscape(tag)
}

func deleteActionURL(repository, tag string) string {
	return tagURL(repository, tag) + "/actions/delete"
}

func isDeleteActionPath(path string) bool {
	_, _, err := parseDeleteActionPath(path)
	return err == nil
}

func parseDeleteActionPath(path string) (repository, tag string, err error) {
	const suffix = "/actions/delete"
	if !strings.HasSuffix(path, suffix) {
		return "", "", errUnknownBrowsePath
	}
	return parseBrowsePath(strings.TrimSuffix(path, suffix))
}

func parseBrowsePath(path string) (repository, tag string, err error) {
	const prefix = "/repositories/"
	if path == "/" {
		return "", "", nil
	}
	if !strings.HasPrefix(path, prefix) {
		return "", "", errUnknownBrowsePath
	}

	segments := strings.Split(strings.TrimPrefix(path, prefix), "/")
	for _, segment := range segments {
		if segment == "" {
			return "", "", errors.New("empty path segment")
		}
	}

	if len(segments) >= 3 && segments[len(segments)-2] == "@tag" {
		repository = strings.Join(segments[:len(segments)-2], "/")
		tag = segments[len(segments)-1]
		if !validRepository(repository) || !tagPattern.MatchString(tag) {
			return "", "", errors.New("invalid repository or tag path")
		}
		return repository, tag, nil
	}

	repository = strings.Join(segments, "/")
	if !validRepository(repository) {
		return "", "", errors.New("invalid repository path")
	}
	return repository, "", nil
}

func handleBrowse(w http.ResponseWriter, r *http.Request, registry *registryClient, logger *slog.Logger, deleteEnabled bool) {
	repository, tag, err := parseBrowsePath(r.URL.Path)
	if errors.Is(err, errUnknownBrowsePath) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		invalidRequest(w, logger, "Repository or tag path is invalid.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	page := browsePage{
		Repository:    repository,
		Tag:           tag,
		DeleteEnabled: deleteEnabled,
	}
	operation := "list repositories"
	switch {
	case tag != "":
		operation = "load image details"
		page.Image, err = registry.image(ctx, repository, tag)
		page.HasImage = err == nil
		if err == nil && deleteEnabled {
			if !digestPattern.MatchString(page.Image.Digest) {
				page.DeleteUnavailable = true
			} else {
				page.DeleteTags, err = registry.tagsForDigest(ctx, repository, page.Image.Digest)
				if err != nil {
					logRequestError(logger, "resolve tags affected by image deletion", err)
					page.DeleteTags = nil
					page.DeleteUnavailable = true
					err = nil
				} else if !contains(page.DeleteTags, tag) {
					page.DeleteTags = nil
					page.DeleteUnavailable = true
				}
			}
		}
	case repository != "":
		operation = "list tags"
		page.TagGroups, err = registry.tagGroups(ctx, repository)
	default:
		page.Repositories, err = registry.catalog(ctx)
	}
	if err != nil {
		writeRegistryError(w, logger, operation, "Registry unavailable", err)
		return
	}

	logger.Debug("registry browse completed",
		"operation", operation,
		"repository", repository,
		"tag", tag,
	)
	if err := browseTemplate.Execute(w, page); err != nil {
		logger.Error("render browse page", "error", err)
	}
}

func handleDeleteConfirmation(w http.ResponseWriter, r *http.Request, registry *registryClient, logger *slog.Logger, deleteEnabled bool) {
	if !deleteEnabled {
		http.NotFound(w, r)
		return
	}
	repository, tag, err := parseDeleteActionPath(r.URL.Path)
	if errors.Is(err, errUnknownBrowsePath) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		invalidRequest(w, logger, "Repository or tag path is invalid.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	digest, err := registry.manifestDigest(ctx, repository, tag)
	if err != nil {
		writeRegistryError(w, logger, "prepare image deletion", "Could not prepare deletion", err)
		return
	}
	tags, err := registry.tagsForDigest(ctx, repository, digest)
	if err != nil {
		writeRegistryError(w, logger, "list tags affected by deletion", "Could not prepare deletion", err)
		return
	}
	if len(tags) == 0 || !contains(tags, tag) {
		logger.Warn("image deletion confirmation became stale", "repository", repository, "tag", tag, "digest", digest)
		renderErrorPage(w, logger, http.StatusConflict, "Image changed", "The tag no longer points to the same image. Return to the image details and try again.")
		return
	}

	page := deleteConfirmationPage{Repository: repository, Tag: tag, Digest: digest, Tags: tags}
	logger.Info("image deletion confirmation prepared",
		"repository", repository,
		"tag", tag,
		"digest", digest,
		"affected_tag_count", len(tags),
	)
	if err := deleteConfirmationTemplate.Execute(w, page); err != nil {
		logger.Error("render delete confirmation page", "error", err)
	}
}

func handleDelete(w http.ResponseWriter, r *http.Request, registry *registryClient, logger *slog.Logger, deleteEnabled bool) {
	if !deleteEnabled {
		http.NotFound(w, r)
		return
	}
	repository, tag, err := parseDeleteActionPath(r.URL.Path)
	if errors.Is(err, errUnknownBrowsePath) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		invalidRequest(w, logger, "Repository or tag path is invalid.")
		return
	}
	if !sameOrigin(r) {
		logger.Warn("image deletion request rejected",
			"reason", "same-origin verification failed",
			"origin", r.Header.Get("Origin"),
			"fetch_site", r.Header.Get("Sec-Fetch-Site"),
			"referer_present", r.Referer() != "",
			"expected_scheme", requestScheme(r),
			"expected_host", r.Host,
		)
		renderErrorPage(w, logger, http.StatusForbidden, "Request rejected", "Submit image deletion from the same scheme and host used to open this page.")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	if err := r.ParseForm(); err != nil {
		invalidRequest(w, logger, "Delete confirmation form is invalid or too large.")
		return
	}
	if r.PostForm.Get("confirm") != "delete" {
		invalidRequest(w, logger, "Explicit delete confirmation is required.")
		return
	}
	digest := r.PostForm.Get("digest")
	submittedTags := append([]string(nil), r.PostForm["tag"]...)
	if !digestPattern.MatchString(digest) || len(submittedTags) == 0 {
		invalidRequest(w, logger, "The confirmed image digest or tag list is invalid.")
		return
	}
	for _, submittedTag := range submittedTags {
		if !tagPattern.MatchString(submittedTag) {
			invalidRequest(w, logger, "The confirmed tag list is invalid.")
			return
		}
	}
	sort.Strings(submittedTags)

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	currentDigest, err := registry.manifestDigest(ctx, repository, tag)
	if err != nil {
		writeRegistryError(w, logger, "verify image before deletion", "Could not delete image", err)
		return
	}
	if currentDigest != digest {
		logger.Warn("image deletion confirmation became stale", "repository", repository, "tag", tag, "confirmed_digest", digest, "current_digest", currentDigest)
		renderErrorPage(w, logger, http.StatusConflict, "Image changed", "The tag now points to a different image. Return to the image details and review the deletion again.")
		return
	}
	currentTags, err := registry.tagsForDigest(ctx, repository, digest)
	if err != nil {
		writeRegistryError(w, logger, "verify tags before deletion", "Could not delete image", err)
		return
	}
	if strings.Join(currentTags, "\x00") != strings.Join(submittedTags, "\x00") || !contains(currentTags, tag) {
		logger.Warn("image deletion confirmation has stale tags",
			"repository", repository,
			"tag", tag,
			"digest", digest,
			"confirmed_tag_count", len(submittedTags),
			"current_tag_count", len(currentTags),
		)
		renderErrorPage(w, logger, http.StatusConflict, "Tags changed", "The tags pointing to this image changed since confirmation. Review the current tag list and confirm again.")
		return
	}
	logger.Warn("deleting registry image",
		"repository", repository,
		"tag", tag,
		"digest", digest,
		"affected_tag_count", len(currentTags),
	)
	if err := registry.deleteManifest(ctx, repository, digest); err != nil {
		writeRegistryError(w, logger, "delete registry manifest", "Could not delete image", err)
		return
	}

	logger.Info("registry image deleted",
		"repository", repository,
		"tag", tag,
		"digest", digest,
		"affected_tag_count", len(currentTags),
	)
	http.Redirect(w, r, repositoryURL(repository), http.StatusSeeOther)
}

func sameOrigin(r *http.Request) bool {
	rawOrigin := r.Header.Get("Origin")
	if rawOrigin == "" || rawOrigin == "null" {
		if fetchSite := r.Header.Get("Sec-Fetch-Site"); fetchSite != "" {
			return strings.EqualFold(fetchSite, "same-origin")
		}
		return sameOriginReferer(r)
	}

	origin, err := url.Parse(rawOrigin)
	if err != nil ||
		(origin.Scheme != "http" && origin.Scheme != "https") ||
		origin.Host == "" ||
		origin.User != nil ||
		origin.Path != "" ||
		origin.RawQuery != "" ||
		origin.Fragment != "" ||
		!strings.EqualFold(origin.Host, r.Host) {
		return false
	}

	return strings.EqualFold(origin.Scheme, requestScheme(r))
}

func sameOriginReferer(r *http.Request) bool {
	referer, err := url.Parse(r.Referer())
	return err == nil &&
		(referer.Scheme == "http" || referer.Scheme == "https") &&
		referer.Host != "" &&
		referer.User == nil &&
		strings.EqualFold(referer.Host, r.Host) &&
		strings.EqualFold(referer.Scheme, requestScheme(r))
}

func requestScheme(r *http.Request) string {
	scheme := r.URL.Scheme
	if scheme == "" {
		if r.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	if forwardedScheme := strings.ToLower(r.Header.Get("X-Forwarded-Proto")); forwardedScheme == "http" || forwardedScheme == "https" {
		scheme = forwardedScheme
	}
	return scheme
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func writeRegistryError(w http.ResponseWriter, logger *slog.Logger, operation, title string, err error) {
	logRequestError(logger, operation, err)
	status := http.StatusBadGateway
	var registryErr *registryError
	if errors.As(err, &registryErr) && registryErr.statusCode == http.StatusNotFound {
		status = http.StatusNotFound
	}
	renderErrorPage(w, logger, status, title, requestErrorMessage(err))
}

func renderErrorPage(w http.ResponseWriter, logger *slog.Logger, status int, title, message string) {
	w.WriteHeader(status)
	if err := errorPage.Execute(w, pageError{Title: title, Message: message}); err != nil {
		logger.Error("render error page", "error", err)
	}
}

func sortLabels(labels []label) {
	sort.Slice(labels, func(i, j int) bool {
		return strings.Compare(labels[i].Name, labels[j].Name) < 0
	})
}
