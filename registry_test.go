package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func testLogger(output io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(output, nil))
}

func TestCatalogPaginates(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Query().Get("last"))
		if r.URL.Query().Get("n") != "3" {
			t.Errorf("page size = %q, want 3", r.URL.Query().Get("n"))
		}
		switch r.URL.Query().Get("last") {
		case "":
			w.Header().Set("Link", `</v2/_catalog?n=3&last=bravo>; rel="next"`)
			fmt.Fprint(w, `{"repositories":["alpha","bravo"]}`)
		case "bravo":
			fmt.Fprint(w, `{"repositories":["charlie"]}`)
		default:
			t.Errorf("unexpected last value %q", r.URL.Query().Get("last"))
		}
	}))
	defer server.Close()

	registry, err := newRegistry(server.URL, time.Second, 3)
	if err != nil {
		t.Fatal(err)
	}
	got, err := registry.catalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "alpha,bravo,charlie" {
		t.Fatalf("catalog = %v", got)
	}
	if len(requests) != 2 || requests[1] != "bravo" {
		t.Fatalf("page cursors = %v", requests)
	}
}

func TestTagsPaginateUsingRegistryLink(t *testing.T) {
	var cursors []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("n") != "100" {
			t.Errorf("page size = %q, want 100", r.URL.Query().Get("n"))
		}
		cursors = append(cursors, r.URL.Query().Get("last"))
		switch r.URL.Query().Get("last") {
		case "":
			w.Header().Set("Link", `</v2/team/app/tags/list?n=100&last=alpha>; rel="next"`)
			fmt.Fprint(w, `{"name":"team/app","tags":["alpha"]}`)
		case "alpha":
			fmt.Fprint(w, `{"name":"team/app","tags":["bravo","charlie"]}`)
		default:
			t.Errorf("unexpected tag cursor %q", r.URL.Query().Get("last"))
		}
	}))
	defer server.Close()

	registry, err := newRegistry(server.URL, time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	got, err := registry.tags(context.Background(), "team/app")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "alpha,bravo,charlie" {
		t.Fatalf("tags = %v", got)
	}
	if len(cursors) != 2 || cursors[0] != "" || cursors[1] != "alpha" {
		t.Fatalf("tag cursors = %v", cursors)
	}
}

func TestImageLoadsMetadataWithoutEnvironment(t *testing.T) {
	manifestDigest := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/manifests/latest"):
			w.Header().Set("Docker-Content-Digest", manifestDigest)
			if !strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.manifest.v1+json") {
				t.Error("manifest request did not advertise OCI support")
			}
			fmt.Fprint(w, `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":123}}`)
		case strings.HasSuffix(r.URL.Path, "/blobs/sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"):
			fmt.Fprint(w, `{"created":"2025-01-01T00:00:00Z","author":"example","architecture":"amd64","os":"linux","config":{"Labels":{"version":"1","name":"demo"},"Env":["SECRET=hidden"]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	registry, err := newRegistry(server.URL, time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	got, err := registry.image(context.Background(), "team/app", "latest")
	if err != nil {
		t.Fatal(err)
	}
	if got.Digest != manifestDigest || got.MediaType != "application/vnd.oci.image.manifest.v1+json" || got.IsIndex {
		t.Fatalf("image-level metadata = %#v", got)
	}
	if len(got.Platforms) != 1 {
		t.Fatalf("got %d platforms, want 1", len(got.Platforms))
	}
	platform := got.Platforms[0]
	if platform.Created != "2025-01-01T00:00:00Z" || platform.Author != "example" || platform.Architecture != "amd64" || platform.OS != "linux" {
		t.Fatalf("platform metadata = %#v", platform)
	}
	if len(platform.Labels) != 2 || platform.Labels[0].Name != "name" || platform.Labels[1].Name != "version" {
		t.Fatalf("platform labels = %#v", platform.Labels)
	}
}

func TestImageLoadsPlatformManifestDetails(t *testing.T) {
	indexDigest := "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	amd64Manifest := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	arm64Manifest := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	attestationManifest := "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	amd64Config := "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	arm64Config := "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	missingManifest := "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/team/app/manifests/latest":
			w.Header().Set("Docker-Content-Digest", indexDigest)
			fmt.Fprintf(w, `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":321,"platform":{"os":"linux","architecture":"amd64"}},{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":654,"platform":{"os":"linux","architecture":"arm64","variant":"v8"}},{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":321,"platform":{"os":"linux","architecture":"s390x"}},{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":837,"platform":{"os":"unknown","architecture":"unknown"},"annotations":{"vnd.docker.reference.digest":%q,"vnd.docker.reference.type":"attestation-manifest"}}]}`, amd64Manifest, arm64Manifest, missingManifest, attestationManifest, amd64Manifest)
		case "/v2/team/app/manifests/" + amd64Manifest:
			fmt.Fprintf(w, `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":%q,"size":111}}`, amd64Config)
		case "/v2/team/app/manifests/" + arm64Manifest:
			fmt.Fprintf(w, `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":%q,"size":222}}`, arm64Config)
		case "/v2/team/app/blobs/" + amd64Config:
			fmt.Fprint(w, `{"created":"2025-01-01T00:00:00Z","author":"amd64 author","architecture":"amd64","os":"linux","config":{"Labels":{"arch":"amd64"}}}`)
		case "/v2/team/app/blobs/" + arm64Config:
			fmt.Fprint(w, `{"created":"2025-01-02T00:00:00Z","author":"arm64 author","architecture":"arm64","os":"linux","variant":"v8","config":{"Labels":{"arch":"arm64"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	registry, err := newRegistry(server.URL, time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	got, err := registry.image(context.Background(), "team/app", "latest")
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsIndex || got.Digest != indexDigest || len(got.Platforms) != 3 {
		t.Fatalf("image index details = %#v", got)
	}
	if p := got.Platforms[0]; p.OS != "linux" || p.Architecture != "amd64" || p.ManifestDigest != amd64Manifest || p.ManifestSize != 321 || p.ConfigDigest != amd64Config || p.ConfigSize != 111 || p.Author != "amd64 author" || p.Created != "2025-01-01T00:00:00Z" || p.Labels[0].Value != "amd64" {
		t.Errorf("first platform details = %#v", p)
	}
	if p := got.Platforms[1]; p.OS != "linux" || p.Architecture != "arm64" || p.Variant != "v8" || p.ManifestDigest != arm64Manifest || p.ManifestSize != 654 || p.ConfigDigest != arm64Config || p.ConfigSize != 222 || p.Author != "arm64 author" || p.Created != "2025-01-02T00:00:00Z" || p.Labels[0].Value != "arm64" {
		t.Errorf("second platform details = %#v", p)
	}
	if p := got.Platforms[2]; p.Architecture != "s390x" || p.ManifestDigest != missingManifest || !p.MetadataUnavailable {
		t.Errorf("platform with missing manifest = %#v", p)
	}
	if len(got.Attestations) != 1 {
		t.Fatalf("got %d attestations, want 1", len(got.Attestations))
	}
	attestation := got.Attestations[0]
	if attestation.Digest != attestationManifest || attestation.Size != 837 || len(attestation.Annotations) != 2 {
		t.Fatalf("attestation descriptor = %#v", attestation)
	}
	if attestation.Annotations[0].Name != "vnd.docker.reference.digest" || attestation.Annotations[0].Value != amd64Manifest {
		t.Errorf("attestation reference annotation = %#v", attestation.Annotations[0])
	}
}

func TestTagGroupsGroupTagsByManifestDigest(t *testing.T) {
	firstDigest := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	secondDigest := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	firstConfig := "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	secondConfig := "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	untimedDigest := "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	missingPlatform := "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/team/app/tags/list" {
			fmt.Fprint(w, `{"tags":["stable","old","latest","untimed"]}`)
			return
		}
		if r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/v2/team/app/manifests/" + firstDigest:
				fmt.Fprintf(w, `{"schemaVersion":2,"config":{"digest":%q}}`, firstConfig)
			case "/v2/team/app/manifests/" + secondDigest:
				fmt.Fprintf(w, `{"schemaVersion":2,"config":{"digest":%q}}`, secondConfig)
			case "/v2/team/app/manifests/" + untimedDigest:
				fmt.Fprintf(w, `{"manifests":[{"digest":%q}]}`, missingPlatform)
			case "/v2/team/app/blobs/" + firstConfig:
				fmt.Fprint(w, `{"created":"2025-01-01T00:00:00Z"}`)
			case "/v2/team/app/blobs/" + secondConfig:
				fmt.Fprint(w, `{"created":"2025-02-01T00:00:00Z"}`)
			default:
				http.NotFound(w, r)
			}
			return
		}
		if r.Method != http.MethodHead {
			t.Errorf("manifest request method = %q, want HEAD", r.Method)
		}
		switch r.URL.Path {
		case "/v2/team/app/manifests/stable", "/v2/team/app/manifests/latest":
			w.Header().Set("Docker-Content-Digest", firstDigest)
		case "/v2/team/app/manifests/old":
			w.Header().Set("Docker-Content-Digest", secondDigest)
		case "/v2/team/app/manifests/untimed":
			w.Header().Set("Docker-Content-Digest", untimedDigest)
		case "/v2/team/app/manifests/" + missingPlatform:
			http.NotFound(w, r)
			return
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	registry, err := newRegistry(server.URL, time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	groups, err := registry.tagGroups(context.Background(), "team/app")
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 3 {
		t.Fatalf("got %d groups, want 3: %#v", len(groups), groups)
	}
	if groups[0].Digest != secondDigest || strings.Join(groups[0].Tags, ",") != "old" || groups[0].Created != "2025-02-01T00:00:00Z" {
		t.Errorf("first group = %#v", groups[0])
	}
	if groups[1].Digest != firstDigest || strings.Join(groups[1].Tags, ",") != "latest,stable" || groups[1].Created != "2025-01-01T00:00:00Z" {
		t.Errorf("second group = %#v", groups[1])
	}
	if groups[2].Digest != untimedDigest || strings.Join(groups[2].Tags, ",") != "untimed" || groups[2].Created != "" {
		t.Errorf("undated group = %#v", groups[2])
	}
}

func TestImageCreatedUsesNewestPlatformTimestamp(t *testing.T) {
	indexDigest := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	olderManifest := "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	newerManifest := "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	olderConfig := "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	newerConfig := "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/team/app/manifests/" + indexDigest:
			fmt.Fprintf(w, `{"manifests":[{"digest":%q},{"digest":%q}]}`, olderManifest, newerManifest)
		case "/v2/team/app/manifests/" + olderManifest:
			fmt.Fprintf(w, `{"config":{"digest":%q}}`, olderConfig)
		case "/v2/team/app/manifests/" + newerManifest:
			fmt.Fprintf(w, `{"config":{"digest":%q}}`, newerConfig)
		case "/v2/team/app/blobs/" + olderConfig:
			fmt.Fprint(w, `{"created":"2025-01-01T00:00:00Z"}`)
		case "/v2/team/app/blobs/" + newerConfig:
			fmt.Fprint(w, `{"created":"2025-03-01T00:00:00Z"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	registry, err := newRegistry(server.URL, time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	created, err := registry.imageCreated(context.Background(), "team/app", indexDigest)
	if err != nil {
		t.Fatal(err)
	}
	if created != "2025-03-01T00:00:00Z" {
		t.Fatalf("created = %q, want newest platform timestamp", created)
	}
}

func TestRegistryRejectsUnsafeEndpointAndRedirect(t *testing.T) {
	for _, endpoint := range []string{
		"file:///tmp/registry",
		"http://user:password@example.com",
		"http://example.com?token=secret",
		"http://example.com/../registry",
	} {
		if _, err := newRegistry(endpoint, time.Second, 100); err == nil {
			t.Errorf("newRegistry(%q) succeeded; want error", endpoint)
		}
	}

	targetCalled := make(chan struct{}, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalled <- struct{}{}
		fmt.Fprint(w, `{"repositories":[]}`)
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirect.Close()

	registry, err := newRegistry(redirect.URL, time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.catalog(context.Background()); err == nil {
		t.Fatal("catalog followed a registry redirect")
	}
	select {
	case <-targetCalled:
		t.Fatal("request was sent to an unconfigured host")
	default:
	}
}

func TestBrowseRejectsInvalidRepository(t *testing.T) {
	registry, err := newRegistry("http://127.0.0.1:5000", time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	logger := testLogger(io.Discard)
	request := httptest.NewRequest(http.MethodGet, "/repositories/UPPERCASE", nil)
	response := httptest.NewRecorder()
	newApp(registry, logger, false).ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.Code)
	}
}

func TestDeleteConfirmationAndSubmission(t *testing.T) {
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const otherDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	deleted := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/team/app/tags/list":
			fmt.Fprint(w, `{"name":"team/app","tags":["latest","stable","old"]}`)
		case r.Method == http.MethodHead && strings.HasPrefix(r.URL.Path, "/v2/team/app/manifests/"):
			tag := strings.TrimPrefix(r.URL.Path, "/v2/team/app/manifests/")
			if tag == "latest" || tag == "stable" {
				w.Header().Set("Docker-Content-Digest", digest)
			} else if tag == "old" {
				w.Header().Set("Docker-Content-Digest", otherDigest)
			} else {
				t.Errorf("unexpected manifest reference %q", tag)
				http.NotFound(w, r)
			}
		case r.Method == http.MethodDelete:
			deleted <- r.URL.Path
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected registry request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	registry, err := newRegistry(server.URL, time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	var logOutput strings.Builder
	logger := testLogger(&logOutput)
	path := deleteActionURL("team/app", "latest")

	getRequest := httptest.NewRequest(http.MethodGet, "http://frontend.test"+path, nil)
	getResponse := httptest.NewRecorder()
	newApp(registry, logger, true).ServeHTTP(getResponse, getRequest)
	if getResponse.Code != http.StatusOK {
		t.Fatalf("confirmation status = %d, want 200: %s", getResponse.Code, getResponse.Body.String())
	}
	for _, expected := range []string{"<li>latest</li>", "<li>stable</li>", digest, "all tags"} {
		if !strings.Contains(getResponse.Body.String(), expected) {
			t.Errorf("confirmation page does not contain %q", expected)
		}
	}
	select {
	case <-deleted:
		t.Fatal("confirmation page deleted the image before POST")
	default:
	}

	form := url.Values{
		"digest":  {digest},
		"confirm": {"delete"},
		"tag":     {"latest", "stable"},
	}
	postRequest := httptest.NewRequest(http.MethodPost, "http://frontend.test"+path, strings.NewReader(form.Encode()))
	postRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postRequest.Header.Set("Origin", "http://frontend.test")
	postResponse := httptest.NewRecorder()
	newApp(registry, logger, true).ServeHTTP(postResponse, postRequest)
	if postResponse.Code != http.StatusSeeOther {
		t.Fatalf("delete status = %d, want 303: %s", postResponse.Code, postResponse.Body.String())
	}
	if got, want := postResponse.Header().Get("Location"), "/repositories/team/app"; got != want {
		t.Errorf("delete redirect = %q, want %q", got, want)
	}
	select {
	case got := <-deleted:
		if want := "/v2/team/app/manifests/" + digest; got != want {
			t.Errorf("DELETE path = %q, want %q", got, want)
		}
	default:
		t.Fatal("registry did not receive a manifest DELETE request")
	}
	if !strings.Contains(logOutput.String(), "registry image deleted") ||
		!strings.Contains(logOutput.String(), "affected_tag_count=2") {
		t.Errorf("successful deletion was not logged with affected tag count: %q", logOutput.String())
	}
}

func TestRequestLoggingIncludesHTTPResult(t *testing.T) {
	var logOutput strings.Builder
	app := newApp(nil, newLogger(&logOutput, slog.LevelInfo), false)
	request := httptest.NewRequest(http.MethodGet, "http://frontend.test/healthz?secret=do-not-log", nil)
	response := httptest.NewRecorder()

	app.ServeHTTP(response, request)

	if response.Code != http.StatusNoContent {
		t.Fatalf("health status = %d, want 204", response.Code)
	}
	for _, field := range []string{`"msg":"HTTP request"`, `"method":"GET"`, `"path":"/healthz"`, `"status":204`, `"duration_ms":`} {
		if !strings.Contains(logOutput.String(), field) {
			t.Errorf("request log does not contain %q: %s", field, logOutput.String())
		}
	}
	if strings.Contains(logOutput.String(), "do-not-log") {
		t.Error("request log included the query string")
	}
}

func TestBrowseOperationIsLoggedAtDebug(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/_catalog" {
			t.Errorf("unexpected registry path %q", r.URL.Path)
		}
		fmt.Fprint(w, `{"repositories":[]}`)
	}))
	defer server.Close()

	registry, err := newRegistry(server.URL, time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	var logOutput strings.Builder
	app := newApp(registry, newLogger(&logOutput, slog.LevelDebug), false)
	request := httptest.NewRequest(http.MethodGet, "http://frontend.test/", nil)
	response := httptest.NewRecorder()

	app.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("browse status = %d, want 200: %s", response.Code, response.Body.String())
	}
	if !strings.Contains(logOutput.String(), `"operation":"list repositories"`) {
		t.Errorf("debug log did not include completed browse operation: %s", logOutput.String())
	}
}

func TestDeleteRejectsDisabledAndCrossOriginRequests(t *testing.T) {
	registry, err := newRegistry("http://127.0.0.1:5000", time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	path := deleteActionURL("team/app", "latest")

	for _, test := range []struct {
		name          string
		deleteEnabled bool
		origin        string
		wantStatus    int
	}{
		{name: "disabled", deleteEnabled: false, origin: "http://frontend.test", wantStatus: http.StatusNotFound},
		{name: "cross origin", deleteEnabled: true, origin: "http://attacker.test", wantStatus: http.StatusForbidden},
		{name: "cross scheme", deleteEnabled: true, origin: "https://frontend.test", wantStatus: http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logOutput strings.Builder
			logger := testLogger(&logOutput)
			request := httptest.NewRequest(http.MethodPost, "http://frontend.test"+path, strings.NewReader("confirm=delete"))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			request.Header.Set("Origin", test.origin)
			response := httptest.NewRecorder()
			newApp(registry, logger, test.deleteEnabled).ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.Code, test.wantStatus)
			}
			if test.deleteEnabled && !strings.Contains(logOutput.String(), "image deletion request rejected") {
				t.Errorf("origin rejection was not logged with diagnostic details: %q", logOutput.String())
			}
		})
	}

	var output strings.Builder
	if err := browseTemplate.Execute(&output, browsePage{
		Repository: "team/app",
		Tag:        "latest",
		HasImage:   true,
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "Review image deletion") {
		t.Fatal("delete action rendered while deletion is disabled")
	}
}

func TestSameOriginAllowsOpaqueOriginOnlyWithSameOriginEvidence(t *testing.T) {
	tests := []struct {
		name        string
		origin      string
		fetchSite   string
		referer     string
		wantAllowed bool
	}{
		{name: "same-origin fetch metadata", origin: "null", fetchSite: "same-origin", wantAllowed: true},
		{name: "matching referer fallback", origin: "null", referer: "http://frontend.test/repositories/team/app", wantAllowed: true},
		{name: "cross-site metadata overrides referer", origin: "null", fetchSite: "cross-site", referer: "http://frontend.test/", wantAllowed: false},
		{name: "no same-origin evidence", origin: "null", wantAllowed: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "http://frontend.test/delete", nil)
			request.Header.Set("Origin", test.origin)
			if test.fetchSite != "" {
				request.Header.Set("Sec-Fetch-Site", test.fetchSite)
			}
			if test.referer != "" {
				request.Header.Set("Referer", test.referer)
			}
			if got := sameOrigin(request); got != test.wantAllowed {
				t.Errorf("sameOrigin() = %t, want %t", got, test.wantAllowed)
			}
		})
	}
}

func TestDeleteRejectsStaleTagList(t *testing.T) {
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	deleted := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/team/app/tags/list":
			fmt.Fprint(w, `{"name":"team/app","tags":["latest","stable"]}`)
		case r.Method == http.MethodHead && strings.HasPrefix(r.URL.Path, "/v2/team/app/manifests/"):
			w.Header().Set("Docker-Content-Digest", digest)
		case r.Method == http.MethodDelete:
			deleted <- struct{}{}
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected registry request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	registry, err := newRegistry(server.URL, time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{
		"digest":  {digest},
		"confirm": {"delete"},
		"tag":     {"latest"},
	}
	request := httptest.NewRequest(http.MethodPost,
		"http://frontend.test"+deleteActionURL("team/app", "latest"),
		strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", "http://frontend.test")
	response := httptest.NewRecorder()
	newApp(registry, testLogger(io.Discard), true).ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", response.Code, response.Body.String())
	}
	select {
	case <-deleted:
		t.Fatal("registry manifest was deleted after the confirmed tag list changed")
	default:
	}
}

func TestDeletionConfigurationIsOptIn(t *testing.T) {
	t.Setenv("APP_ADDR", ":8080")
	t.Setenv("REGISTRY_URL", "http://localhost:5000")
	t.Setenv("REGISTRY_TIMEOUT", "")
	t.Setenv("REGISTRY_PAGE_SIZE", "")
	t.Setenv("LOG_LEVEL", "")

	t.Setenv("REGISTRY_DELETE_ENABLED", "")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.registryDeleteEnabled {
		t.Fatal("registry deletion is enabled by default")
	}

	t.Setenv("REGISTRY_DELETE_ENABLED", "true")
	cfg, err = loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.registryDeleteEnabled {
		t.Fatal("REGISTRY_DELETE_ENABLED=true did not enable deletion")
	}

	t.Setenv("REGISTRY_DELETE_ENABLED", "maybe")
	if _, err := loadConfig(); err == nil {
		t.Fatal("invalid REGISTRY_DELETE_ENABLED value was accepted")
	}
}

func TestLogLevelConfiguration(t *testing.T) {
	t.Setenv("APP_ADDR", ":8080")
	t.Setenv("REGISTRY_URL", "http://localhost:5000")
	t.Setenv("REGISTRY_TIMEOUT", "")
	t.Setenv("REGISTRY_PAGE_SIZE", "")
	t.Setenv("REGISTRY_DELETE_ENABLED", "")

	tests := []struct {
		value   string
		want    slog.Level
		wantErr bool
	}{
		{value: "", want: slog.LevelInfo},
		{value: "DEBUG", want: slog.LevelDebug},
		{value: "info", want: slog.LevelInfo},
		{value: " Warn ", want: slog.LevelWarn},
		{value: "warning", want: slog.LevelWarn},
		{value: "error", want: slog.LevelError},
		{value: "trace", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.value, func(t *testing.T) {
			t.Setenv("LOG_LEVEL", test.value)
			cfg, err := loadConfig()
			if (err != nil) != test.wantErr {
				t.Fatalf("loadConfig() error = %v, wantErr %t", err, test.wantErr)
			}
			if err == nil && cfg.logLevel != test.want {
				t.Errorf("log level = %s, want %s", cfg.logLevel, test.want)
			}
		})
	}
}

func TestBrowsePathsUseRepositoryPaths(t *testing.T) {
	tests := []struct {
		path       string
		repository string
		tag        string
		wantErr    bool
	}{
		{path: "/", repository: ""},
		{path: "/repositories/team/app", repository: "team/app"},
		{path: "/repositories/team/app/@tag/v1.2", repository: "team/app", tag: "v1.2"},
		{path: "/repositories/team/app/@tag", wantErr: true},
		{path: "/repositories/team/app/@tag/bad%tag", wantErr: true},
		{path: "/other/path", wantErr: true},
	}
	for _, test := range tests {
		repository, tag, err := parseBrowsePath(test.path)
		if (err != nil) != test.wantErr {
			t.Errorf("parseBrowsePath(%q) error = %v, wantErr %v", test.path, err, test.wantErr)
			continue
		}
		if repository != test.repository || tag != test.tag {
			t.Errorf("parseBrowsePath(%q) = (%q, %q), want (%q, %q)", test.path, repository, tag, test.repository, test.tag)
		}
	}

	if got, want := repositoryURL("team/app"), "/repositories/team/app"; got != want {
		t.Errorf("repositoryURL() = %q, want %q", got, want)
	}
	if got, want := tagURL("team/app", "v1.2"), "/repositories/team/app/@tag/v1.2"; got != want {
		t.Errorf("tagURL() = %q, want %q", got, want)
	}
}

func TestBrowsePageRendersPathLinks(t *testing.T) {
	page := browsePage{
		Repositories: []string{"team/app"},
		Repository:   "team/app",
		TagGroups:    []tagGroup{{Digest: "sha256:abc", Tags: []string{"latest", "stable"}}},
	}

	for _, test := range []struct {
		page browsePage
		want string
	}{
		{page: page, want: `href="/static/styles.css"`},
		{page: browsePage{Repositories: page.Repositories}, want: `href="/repositories/team/app"`},
		{page: page, want: `href="/repositories/team/app/@tag/latest"`},
		{page: page, want: `href="/repositories/team/app/@tag/stable"`},
	} {
		var output strings.Builder
		if err := browseTemplate.Execute(&output, test.page); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(output.String(), test.want) {
			t.Errorf("page does not contain %q", test.want)
		}
		if strings.Contains(output.String(), "/healthz") || strings.Contains(output.String(), "Health check") {
			t.Error("browse page exposes a health endpoint link")
		}
	}
}

func TestHealthEndpointRemainsGetOnlyLivenessCheck(t *testing.T) {
	registry, err := newRegistry("http://127.0.0.1:5000", time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	app := newApp(registry, testLogger(io.Discard), false)

	for _, test := range []struct {
		method string
		status int
	}{
		{method: http.MethodGet, status: http.StatusNoContent},
		{method: http.MethodPost, status: http.StatusMethodNotAllowed},
	} {
		request := httptest.NewRequest(test.method, "/healthz", nil)
		response := httptest.NewRecorder()
		app.ServeHTTP(response, request)
		if response.Code != test.status {
			t.Errorf("%s /healthz status = %d, want %d", test.method, response.Code, test.status)
		}
	}
}

func TestStylesheetIsServedWithSameOriginPolicy(t *testing.T) {
	registry, err := newRegistry("http://127.0.0.1:5000", time.Second, 100)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/static/styles.css", nil)
	response := httptest.NewRecorder()
	newApp(registry, testLogger(io.Discard), false).ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("stylesheet status = %d, want 200", response.Code)
	}
	if contentType := response.Header().Get("Content-Type"); !strings.Contains(contentType, "text/css") {
		t.Errorf("stylesheet content type = %q, want text/css", contentType)
	}
	if !strings.Contains(response.Body.String(), ":root {") {
		t.Error("stylesheet response did not contain the embedded CSS")
	}
	policy := response.Header().Get("Content-Security-Policy")
	if !strings.Contains(policy, "style-src 'self'") || strings.Contains(policy, "unsafe-inline") {
		t.Errorf("stylesheet CSP = %q, want same-origin styles without inline styles", policy)
	}
}

func TestMultiArchImageDetailsRenderPlatformAndAttestationInformation(t *testing.T) {
	page := browsePage{
		Repository: "team/app",
		Tag:        "latest",
		HasImage:   true,
		Image: imageDetails{
			Digest:    "sha256:9999999999999999999999999999999999999999999999999999999999999999",
			MediaType: "application/vnd.oci.image.index.v1+json",
			IsIndex:   true,
			Platforms: []imagePlatform{{
				OS:                "linux",
				Architecture:      "arm64",
				Variant:           "v8",
				ManifestDigest:    "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				ManifestMediaType: "application/vnd.oci.image.manifest.v1+json",
				ManifestSize:      654,
				ConfigDigest:      "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				ConfigSize:        123,
				Created:           "2025-01-01T00:00:00Z",
				Author:            "example",
				Labels:            []label{{Name: "version", Value: "1"}},
			}},
			Attestations: []attestationDetails{{
				Digest:    "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
				MediaType: "application/vnd.oci.image.manifest.v1+json",
				Size:      837,
				Annotations: []label{
					{Name: "vnd.docker.reference.digest", Value: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
					{Name: "vnd.docker.reference.type", Value: "attestation-manifest"},
				},
			}},
		},
	}
	var output strings.Builder
	if err := browseTemplate.Execute(&output, page); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{
		"Image information",
		"Index digest",
		"application/vnd.oci.image.index.v1",
		"Platform images",
		"linux / arm64 / v8",
		"Manifest digest",
		"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"Configuration digest",
		"Created",
		"example",
		"version",
		"Attestations",
		"Attestation descriptor",
		"vnd.docker.reference.type",
		"attestation-manifest",
		"654 bytes",
		"123 bytes",
	} {
		if !strings.Contains(output.String(), content) {
			t.Errorf("rendered image details do not contain %q", content)
		}
	}
}

func TestSingleImageDetailsUsePlatformCardLayout(t *testing.T) {
	page := browsePage{
		Repository: "team/app",
		Tag:        "latest",
		HasImage:   true,
		Image: imageDetails{
			Digest:    "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			MediaType: "application/vnd.docker.distribution.manifest.v2+json",
			Platforms: []imagePlatform{{
				OS:           "linux",
				Architecture: "amd64",
				ConfigDigest: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				ConfigSize:   123,
				Created:      "2025-01-01T00:00:00Z",
			}},
		},
	}
	var output strings.Builder
	if err := browseTemplate.Execute(&output, page); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{
		"Manifest digest",
		"application/vnd.docker.distribution.manifest.v2",
		"Platform images",
		"linux / amd64",
		"Configuration digest",
		"Configuration size",
		"Created",
	} {
		if !strings.Contains(output.String(), content) {
			t.Errorf("rendered single-image details do not contain %q", content)
		}
	}
	if strings.Contains(output.String(), "Index digest") {
		t.Error("single-image page labels its digest as an index digest")
	}
}
