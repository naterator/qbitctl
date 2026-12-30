package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/naterator/qbitctl/internal/qbtest"
)

// searchAddTransport supplies the search-result endpoints that are not part of
// the general qBittorrent fixture. All other requests go through the fixture,
// including login and app-version requests, so the test exercises one client
// session from authentication through add.
type searchAddTransport struct {
	metadataStatuses   []int
	metadataBody       string
	metadataErr        error
	metadataHang       bool
	metadataReadyAfter time.Duration
	metadataStarted    time.Time
	addStatus          int
	addBody            string
	onMetadata         func()

	paths           []string
	cookieHeaders   map[string][]string
	metadataRaw     []string
	metadataForms   []url.Values
	metadataTimes   []time.Time
	metadataReplies []int
	addForms        []url.Values
	addTimes        []time.Time
	legacyForms     []url.Values
	err             error
}

func (s *searchAddTransport) roundTrip(delegate http.RoundTripper, req *http.Request) (*http.Response, error) {
	path := req.URL.Path
	s.paths = append(s.paths, path)
	if cookie := req.Header.Get("Cookie"); cookie != "" {
		if s.cookieHeaders == nil {
			s.cookieHeaders = make(map[string][]string)
		}
		s.cookieHeaders[path] = append(s.cookieHeaders[path], cookie)
	}

	switch path {
	case "/api/v2/torrents/fetchMetadata":
		body, err := io.ReadAll(req.Body)
		if closeErr := req.Body.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			s.err = err
			return searchAddResponse(req, http.StatusInternalServerError, ""), nil
		}
		form, err := url.ParseQuery(string(body))
		if err != nil {
			s.err = err
			return searchAddResponse(req, http.StatusInternalServerError, ""), nil
		}
		s.metadataRaw = append(s.metadataRaw, string(body))
		s.metadataForms = append(s.metadataForms, form)
		s.metadataTimes = append(s.metadataTimes, time.Now())
		if s.metadataHang {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		if s.metadataErr != nil {
			return nil, s.metadataErr
		}
		if s.onMetadata != nil {
			onMetadata := s.onMetadata
			s.onMetadata = nil
			onMetadata()
		}
		status := http.StatusOK
		switch {
		case len(s.metadataStatuses) > 0:
			status = s.metadataStatuses[0]
			s.metadataStatuses = s.metadataStatuses[1:]
		case s.metadataReadyAfter > 0:
			if time.Since(s.metadataStarted) < s.metadataReadyAfter {
				status = http.StatusAccepted
			}
		}
		s.metadataReplies = append(s.metadataReplies, status)
		return searchAddResponse(req, status, s.metadataBody), nil

	case "/api/v2/torrents/add":
		form, err := parseSearchAddMultipart(req)
		if err != nil {
			s.err = err
			return searchAddResponse(req, http.StatusInternalServerError, ""), nil
		}
		s.addForms = append(s.addForms, form)
		s.addTimes = append(s.addTimes, time.Now())
		status := s.addStatus
		if status == 0 {
			status = http.StatusOK
		}
		body := s.addBody
		if body == "" {
			body = `{"success_count":1}`
		}
		return searchAddResponse(req, status, body), nil

	case "/api/v2/search/downloadTorrent":
		body, err := io.ReadAll(req.Body)
		if closeErr := req.Body.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			s.err = err
			return searchAddResponse(req, http.StatusInternalServerError, ""), nil
		}
		form, err := url.ParseQuery(string(body))
		if err != nil {
			s.err = err
			return searchAddResponse(req, http.StatusInternalServerError, ""), nil
		}
		s.legacyForms = append(s.legacyForms, form)
		return searchAddResponse(req, http.StatusOK, "Ok."), nil
	}

	return delegate.RoundTrip(req)
}

func searchAddResponse(req *http.Request, status int, body string) *http.Response {
	header := make(http.Header)
	if strings.HasPrefix(body, "{") {
		header.Set("Content-Type", "application/json")
	}
	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func parseSearchAddMultipart(req *http.Request) (url.Values, error) {
	mediaType, params, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil {
		return nil, err
	}
	if mediaType != "multipart/form-data" {
		return nil, fmt.Errorf("content type = %q, want multipart/form-data", mediaType)
	}
	reader := multipart.NewReader(req.Body, params["boundary"])
	values := url.Values{}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			return values, nil
		}
		if err != nil {
			return nil, err
		}
		value, err := io.ReadAll(part)
		_ = part.Close()
		if err != nil {
			return nil, err
		}
		if part.FormName() != "" {
			values.Add(part.FormName(), string(value))
		}
	}
}

func setupSearchAddResults(t *testing.T, appVersion string, results []SearchResult) (*App, *qbTestServer, *searchAddTransport) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	server := newQBTestServer(t)
	server.AppVersion = appVersion
	app := server.newApp()
	transport := &searchAddTransport{}
	delegate := app.client.httpClient.Transport
	app.client.httpClient.Transport = qbtest.RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return transport.roundTrip(delegate, req)
	})

	if err := app.client.loginContext(context.Background()); err != nil {
		t.Fatalf("login: %v", err)
	}
	t.Cleanup(app.Logout)

	if err := app.CacheSearchResults(results); err != nil {
		t.Fatalf("cache search result: %v", err)
	}
	return app, server, transport
}

func setupSearchAddTest(t *testing.T, appVersion string, metadataStatuses []int) (*App, *qbTestServer, *searchAddTransport, int64, string, string) {
	t.Helper()
	const (
		source = "https://search.example/plugin?title=literal+plus&encoded=%2B&raw=%25"
		plugin = "jackett"
	)
	results := []SearchResult{{downloadURL: source, pluginName: plugin}}
	app, server, transport := setupSearchAddResults(t, appVersion, results)
	transport.metadataStatuses = append([]int(nil), metadataStatuses...)
	if results[0].ID == 0 {
		t.Fatal("cached search result did not receive an ID")
	}
	return app, server, transport, results[0].ID, source, plugin
}

func TestAddSearchResultRechecksCachedLegacyVersion(t *testing.T) {
	app, _, transport, id, _, _ := setupSearchAddTest(t, "5.3.0", []int{http.StatusOK})
	app.appVersion, app.apiVersion = "5.0.0", "2.11.0"
	app.compatibilitySource = compatibilitySourceDisk
	if err := app.AddSearchResultWithOptions(id, AddTorrentOptions{Category: "linux"}); err != nil {
		t.Fatal(err)
	}
	if app.appVersion != "5.3.0" || len(transport.metadataForms) != 1 ||
		len(transport.addForms) != 1 || transport.addForms[0].Get("category") != "linux" {
		t.Fatalf("upgrade was not detected: version=%q requests=%v", app.appVersion, transport.paths)
	}
}

func TestAddSearchResultUsesMetadataBeforeAdd(t *testing.T) {
	app, server, transport, id, source, plugin := setupSearchAddTest(t, "5.3.0", []int{http.StatusAccepted, http.StatusOK})

	if err := app.AddSearchResult(id); err != nil {
		t.Fatalf("AddSearchResult: %v", err)
	}
	if transport.err != nil {
		t.Fatalf("mock transport: %v", transport.err)
	}
	wantPaths := []string{
		"/api/v2/auth/login",
		"/api/v2/app/version",
		"/api/v2/torrents/fetchMetadata",
		"/api/v2/torrents/fetchMetadata",
		"/api/v2/torrents/add",
	}
	if strings.Join(transport.paths, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("request paths = %v, want %v", transport.paths, wantPaths)
	}
	if server.LoginCalls != 1 {
		t.Fatalf("login calls = %d, want one shared session", server.LoginCalls)
	}
	for _, path := range wantPaths[1:] {
		for _, cookie := range transport.cookieHeaders[path] {
			if !strings.Contains(cookie, "SID=test-session") {
				t.Fatalf("%s cookie = %q, want shared login session", path, cookie)
			}
		}
	}
	if len(transport.metadataForms) != 2 {
		t.Fatalf("metadata requests = %d, want pending and ready", len(transport.metadataForms))
	}
	expectedSource := strings.ReplaceAll(url.QueryEscape(source), "+", "%20")
	expectedMetadata := (url.Values{"downloader": {plugin}, "source": {expectedSource}}).Encode()
	for i, form := range transport.metadataForms {
		if got := form.Get("source"); got != expectedSource {
			t.Errorf("metadata request %d source = %q, want %q", i, got, expectedSource)
		}
		if got := form.Get("downloader"); got != plugin {
			t.Errorf("metadata request %d downloader = %q, want %q", i, got, plugin)
		}
		if transport.metadataRaw[i] != expectedMetadata {
			t.Errorf("metadata request %d body = %q, want exact %q", i, transport.metadataRaw[i], expectedMetadata)
		}
	}
	if len(transport.addForms) != 1 {
		t.Fatalf("add requests = %d, want one after metadata is ready", len(transport.addForms))
	}
	addForm := transport.addForms[0]
	if got := addForm.Get("urls"); got != source {
		t.Errorf("add urls = %q, want original URL %q", got, source)
	}
	if got := addForm.Get("downloader"); got != plugin {
		t.Errorf("add downloader = %q, want %q", got, plugin)
	}
	if len(transport.legacyForms) != 0 {
		t.Fatalf("legacy search download requests = %d, want zero", len(transport.legacyForms))
	}
}

func TestAddSearchResultMetadataEncodingAcrossServerVersions(t *testing.T) {
	for _, tc := range []struct {
		name          string
		serverVersion string
		cachedVersion string
		legacyDecode  bool
	}{
		{name: "5.3.1", serverVersion: "v5.3.1"},
		{name: "upgrade", serverVersion: "v5.3.1", cachedVersion: "v5.3.0"},
		{name: "rollback", serverVersion: "v5.3.0", cachedVersion: "v5.3.1", legacyDecode: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, _, transport, id, source, plugin := setupSearchAddTest(t, tc.serverVersion, []int{http.StatusOK})
			if tc.cachedVersion != "" {
				app.appVersion, app.apiVersion = tc.cachedVersion, "2.11.0"
				app.compatibilitySource = compatibilitySourceDisk
			}

			if err := app.AddSearchResult(id); err != nil {
				t.Fatalf("AddSearchResult: %v", err)
			}
			if app.appVersion != tc.serverVersion {
				t.Fatalf("app version = %q, want current version %q", app.appVersion, tc.serverVersion)
			}
			if len(transport.metadataForms) != 1 || len(transport.addForms) != 1 {
				t.Fatalf("want one metadata and one add request, got %v", transport.paths)
			}
			metadata := transport.metadataForms[0].Get("source")
			if tc.legacyDecode {
				var err error
				metadata, err = url.PathUnescape(metadata)
				if err != nil {
					t.Fatalf("decode legacy metadata source: %v", err)
				}
			}
			if metadata != source || transport.metadataForms[0].Get("downloader") != plugin {
				t.Errorf("metadata source and plugin = %q, %q, want %q, %q",
					metadata, transport.metadataForms[0].Get("downloader"), source, plugin)
			}
			if got := transport.addForms[0].Get("urls"); got != metadata {
				t.Errorf("add URL = %q, want metadata source %q", got, metadata)
			}
		})
	}
}

func TestAddSearchResultWithOptionsSendsOptions(t *testing.T) {
	app, _, transport, id, _, _ := setupSearchAddTest(t, "5.3.0", []int{http.StatusOK})
	ratio := 1.5
	seedMinutes := int64(60)
	options := AddTorrentOptions{
		Category:              "linux",
		SavePath:              "/downloads/linux",
		Tags:                  "iso,linux",
		Stopped:               true,
		DownloadPath:          "/incomplete",
		SkipChecking:          true,
		SkipCheckingSet:       true,
		SequentialDownload:    true,
		SequentialDownloadSet: true,
		ShareRatioLimit:       &ratio,
		ShareSeedingTimeLimit: &seedMinutes,
		ShareLimitsMode:       "match-all",
		ShareLimitAction:      "stop",
	}
	if err := app.AddSearchResultWithOptions(id, options); err != nil {
		t.Fatalf("AddSearchResultWithOptions: %v", err)
	}
	if transport.err != nil {
		t.Fatalf("mock transport: %v", transport.err)
	}
	if len(transport.addForms) != 1 {
		t.Fatalf("add requests = %d, want one", len(transport.addForms))
	}
	form := transport.addForms[0]
	for field, want := range map[string]string{
		"category":           "linux",
		"savepath":           "/downloads/linux",
		"autoTMM":            "false",
		"tags":               "iso,linux",
		"stopped":            "true",
		"downloadPath":       "/incomplete",
		"useDownloadPath":    "true",
		"seedMode":           "true",
		"sequentialDownload": "true",
		"ratioLimit":         "1.500000",
		"seedingTimeLimit":   "60",
		"shareLimitsMode":    "MatchAll",
		"shareLimitAction":   "Stop",
	} {
		if got := form.Get(field); got != want {
			t.Errorf("add form %s = %q, want %q", field, got, want)
		}
	}
}

func TestAddSearchResultUsesLegacyEndpointBeforeModernVersion(t *testing.T) {
	app, server, transport, id, source, plugin := setupSearchAddTest(t, "5.1.9", nil)

	if err := app.AddSearchResult(id); err != nil {
		t.Fatalf("AddSearchResult: %v", err)
	}
	wantPaths := []string{
		"/api/v2/auth/login",
		"/api/v2/app/version",
		"/api/v2/search/downloadTorrent",
	}
	if strings.Join(transport.paths, ",") != strings.Join(wantPaths, ",") {
		t.Fatalf("request paths = %v, want %v", transport.paths, wantPaths)
	}
	if len(transport.legacyForms) != 1 {
		t.Fatalf("legacy requests = %d, want one", len(transport.legacyForms))
	}
	form := transport.legacyForms[0]
	if got := form.Get("torrentUrl"); got != source {
		t.Errorf("legacy torrentUrl = %q, want %q", got, source)
	}
	if got := form.Get("pluginName"); got != plugin {
		t.Errorf("legacy pluginName = %q, want %q", got, plugin)
	}
	if len(transport.metadataForms) != 0 || len(transport.addForms) != 0 {
		t.Fatalf("modern requests = metadata %d, add %d, want zero", len(transport.metadataForms), len(transport.addForms))
	}
	if server.LoginCalls != 1 {
		t.Fatalf("login calls = %d, want one shared session", server.LoginCalls)
	}
}

func TestAddSearchResultWithOptionsRejectsLegacyEndpoint(t *testing.T) {
	app, _, transport, id, _, _ := setupSearchAddTest(t, "5.1.9", nil)
	err := app.AddSearchResultWithOptions(id, AddTorrentOptions{Category: "linux"})
	if err == nil || !strings.Contains(err.Error(), "require qBittorrent 5.2.0") {
		t.Fatalf("AddSearchResultWithOptions error = %v, want legacy-version explanation", err)
	}
	if len(transport.legacyForms) != 0 || len(transport.addForms) != 0 {
		t.Fatalf("legacy/add requests = %d/%d, want zero after unsupported options", len(transport.legacyForms), len(transport.addForms))
	}
}

func TestAddSearchResultRejectsUnsuccessfulModernAdd(t *testing.T) {
	app, _, transport, id, _, _ := setupSearchAddTest(t, "5.3.0", []int{http.StatusOK})
	transport.addStatus = http.StatusAccepted
	transport.addBody = `{"success_count":0}`

	err := app.AddSearchResult(id)
	if err == nil {
		t.Fatal("AddSearchResult unexpectedly accepted an unsuccessful add response")
	}
	if !strings.Contains(err.Error(), "did not confirm") {
		t.Fatalf("AddSearchResult error = %v, want confirmation failure", err)
	}
	if len(transport.addForms) != 1 {
		t.Fatalf("add requests = %d, want one", len(transport.addForms))
	}
	if len(transport.legacyForms) != 0 {
		t.Fatalf("legacy requests = %d, want zero", len(transport.legacyForms))
	}
}

func TestAddSearchResultCancellationDoesNotAdd(t *testing.T) {
	app, _, transport, id, _, _ := setupSearchAddTest(t, "5.3.0", []int{http.StatusAccepted})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app.Ctx = ctx
	transport.onMetadata = cancel

	err := app.AddSearchResult(id)
	if err == nil {
		t.Fatal("AddSearchResult unexpectedly succeeded after metadata cancellation")
	}
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("AddSearchResult cancellation error = %v", err)
	}
	for _, want := range []string{"phase=metadata", "outcome=canceled", "timeout=1m0s"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("cancellation diagnostic %q missing %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "search.example") {
		t.Errorf("cancellation diagnostic leaked source URL: %v", err)
	}
	if len(transport.addForms) != 0 {
		t.Fatalf("add requests = %d, want zero after cancellation", len(transport.addForms))
	}
	if len(transport.legacyForms) != 0 {
		t.Fatalf("legacy requests = %d, want zero after cancellation", len(transport.legacyForms))
	}
}

func TestValidateSearchMetadataTimeoutBounds(t *testing.T) {
	for _, valid := range []time.Duration{time.Second, 60 * time.Second, 120 * time.Second, 10 * time.Minute} {
		if err := ValidateSearchMetadataTimeout(valid); err != nil {
			t.Errorf("ValidateSearchMetadataTimeout(%s) = %v, want nil", valid, err)
		}
	}
	for _, invalid := range []time.Duration{-time.Second, 0, 999 * time.Millisecond, 10*time.Minute + time.Nanosecond} {
		if err := ValidateSearchMetadataTimeout(invalid); err == nil {
			t.Errorf("ValidateSearchMetadataTimeout(%s) unexpectedly succeeded", invalid)
		}
	}
	options, err := NormalizeAddTorrentOptions(AddTorrentOptions{})
	if err != nil || options.MetadataTimeout != 0 {
		t.Fatalf("zero metadata timeout = %s, %v; want default sentinel", options.MetadataTimeout, err)
	}
	if _, err := NormalizeAddTorrentOptions(AddTorrentOptions{MetadataTimeout: 500 * time.Millisecond}); err == nil {
		t.Fatal("NormalizeAddTorrentOptions accepted a metadata timeout below 1s")
	}
	options, err = NormalizeAddTorrentOptions(AddTorrentOptions{MetadataTimeout: 2 * time.Minute})
	if err != nil || options.MetadataTimeout != 2*time.Minute {
		t.Fatalf("normalized metadata timeout = %s, %v; want 2m", options.MetadataTimeout, err)
	}
}

func TestAddTorrentWithOptionsRejectsMetadataTimeout(t *testing.T) {
	server := newQBTestServer(t)
	app := server.newApp()
	err := app.AddTorrentWithOptions(
		"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		AddTorrentOptions{MetadataTimeout: time.Minute},
	)
	var coded *CodedError
	if !errors.As(err, &coded) || coded.Code != ExitBadArgs ||
		!strings.Contains(err.Error(), "only valid when adding a cached search result") {
		t.Fatalf("AddTorrentWithOptions error = %v, want ExitBadArgs metadata-timeout rejection", err)
	}
	if server.LoginCalls != 0 || len(server.Forms["/api/v2/torrents/add"]) != 0 {
		t.Fatalf("invalid direct add authenticated or submitted: logins=%d forms=%d",
			server.LoginCalls, len(server.Forms["/api/v2/torrents/add"]))
	}
}

func assertAddFormHasNoMetadataTimeout(t *testing.T, form url.Values) {
	t.Helper()
	for key := range form {
		if strings.Contains(strings.ToLower(key), "timeout") {
			t.Errorf("add form unexpectedly includes timeout field %q", key)
		}
	}
}

func TestAddSearchResultMetadataTimeoutIgnoredWhenMetadataWaitSkipped(t *testing.T) {
	t.Run("non-plugin cached URL", func(t *testing.T) {
		const source = "https://download.example/plain.torrent"
		results := []SearchResult{{downloadURL: source}}
		app, _, transport := setupSearchAddResults(t, "5.3.0", results)

		if err := app.AddSearchResultWithOptions(results[0].ID, AddTorrentOptions{MetadataTimeout: time.Minute}); err != nil {
			t.Fatalf("AddSearchResultWithOptions: %v", err)
		}
		if len(transport.metadataForms) != 0 || len(transport.legacyForms) != 0 {
			t.Fatalf("metadata requests = %d, legacy requests = %d, want zero",
				len(transport.metadataForms), len(transport.legacyForms))
		}
		if len(transport.addForms) != 1 {
			t.Fatalf("add requests = %d, want one", len(transport.addForms))
		}
		form := transport.addForms[0]
		if got := form.Get("urls"); got != source {
			t.Errorf("add urls = %q, want %q", got, source)
		}
		assertAddFormHasNoMetadataTimeout(t, form)
	})

	t.Run("cached plugin magnet", func(t *testing.T) {
		const magnet = "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Ubuntu"
		results := []SearchResult{{downloadURL: magnet, pluginName: "jackett"}}
		app, _, transport := setupSearchAddResults(t, "5.3.0", results)

		if err := app.AddSearchResultWithOptions(results[0].ID, AddTorrentOptions{MetadataTimeout: time.Minute}); err != nil {
			t.Fatalf("AddSearchResultWithOptions: %v", err)
		}
		if len(transport.metadataForms) != 0 || len(transport.legacyForms) != 0 {
			t.Fatalf("metadata requests = %d, legacy requests = %d, want zero",
				len(transport.metadataForms), len(transport.legacyForms))
		}
		if len(transport.addForms) != 1 {
			t.Fatalf("add requests = %d, want one", len(transport.addForms))
		}
		form := transport.addForms[0]
		if got := form.Get("urls"); got != magnet {
			t.Errorf("add urls = %q, want %q", got, magnet)
		}
		if got := form.Get("downloader"); got != "" {
			t.Errorf("add downloader = %q, want empty for magnet", got)
		}
		assertAddFormHasNoMetadataTimeout(t, form)
	})

	t.Run("legacy qBittorrent", func(t *testing.T) {
		app, _, transport, id, source, plugin := setupSearchAddTest(t, "5.1.9", nil)

		if err := app.AddSearchResultWithOptions(id, AddTorrentOptions{MetadataTimeout: time.Minute}); err != nil {
			t.Fatalf("AddSearchResultWithOptions: %v", err)
		}
		if len(transport.metadataForms) != 0 || len(transport.addForms) != 0 {
			t.Fatalf("modern requests: metadata=%d add=%d, want zero",
				len(transport.metadataForms), len(transport.addForms))
		}
		if len(transport.legacyForms) != 1 {
			t.Fatalf("legacy requests = %d, want one", len(transport.legacyForms))
		}
		form := transport.legacyForms[0]
		if got := form.Get("torrentUrl"); got != source {
			t.Errorf("legacy torrentUrl = %q, want %q", got, source)
		}
		if got := form.Get("pluginName"); got != plugin {
			t.Errorf("legacy pluginName = %q, want %q", got, plugin)
		}
		assertAddFormHasNoMetadataTimeout(t, form)
	})

	t.Run("legacy options still rejected with timeout", func(t *testing.T) {
		app, _, transport, id, _, _ := setupSearchAddTest(t, "5.1.9", nil)

		err := app.AddSearchResultWithOptions(id, AddTorrentOptions{MetadataTimeout: time.Minute, Category: "linux"})
		if err == nil || !strings.Contains(err.Error(), "search-result add options require qBittorrent 5.2.0") {
			t.Fatalf("legacy options error = %v, want options version rejection", err)
		}
		if len(transport.metadataForms) != 0 || len(transport.addForms) != 0 || len(transport.legacyForms) != 0 {
			t.Fatalf("legacy options requests: metadata=%d add=%d legacy=%d, want zero",
				len(transport.metadataForms), len(transport.addForms), len(transport.legacyForms))
		}
	})

	t.Run("invalid timeout still rejected for non-plugin target", func(t *testing.T) {
		results := []SearchResult{{downloadURL: "https://download.example/plain.torrent"}}
		app, _, transport := setupSearchAddResults(t, "5.3.0", results)
		before := len(transport.paths)

		err := app.AddSearchResultWithOptions(results[0].ID, AddTorrentOptions{MetadataTimeout: 500 * time.Millisecond})
		var coded *CodedError
		if !errors.As(err, &coded) || coded.Code != ExitBadArgs ||
			!strings.Contains(err.Error(), "metadata timeout must be between 1s and 10m0s") {
			t.Fatalf("non-plugin metadata timeout error = %v, want ExitBadArgs bounds rejection", err)
		}
		if len(transport.paths) != before {
			t.Fatalf("invalid timeout made requests: %v", transport.paths[before:])
		}
	})
}

func TestAddSearchResultMetadataWaitDefaultExpiresAt60Seconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, _, transport, id, _, _ := setupSearchAddTest(t, "5.3.0", nil)
		transport.metadataStarted = time.Now()
		transport.metadataReadyAfter = 90 * time.Second
		started := time.Now()

		err := app.AddSearchResult(id)
		if err == nil {
			t.Fatal("AddSearchResult unexpectedly succeeded after the default metadata timeout")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("AddSearchResult error = %v, want context deadline", err)
		}
		text := err.Error()
		for _, want := range []string{
			"phase=metadata", "outcome=timeout", "elapsed=1m0s", "timeout=1m0s", "polls=",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("timeout diagnostic %q missing %q", text, want)
			}
		}
		for _, secret := range []string{"search.example", "literal+plus", "jackett"} {
			if strings.Contains(text, secret) {
				t.Errorf("timeout diagnostic %q leaked %q", text, secret)
			}
		}
		if len(transport.addForms) != 0 {
			t.Fatalf("add requests = %d, want zero after metadata timeout", len(transport.addForms))
		}
		if elapsed := time.Since(started); elapsed != 60*time.Second {
			t.Fatalf("controlled elapsed time = %s, want 60s", elapsed)
		}
		if elapsed := time.Since(transport.metadataStarted); elapsed != 60*time.Second {
			t.Fatalf("fake server time = %s, want 60s", elapsed)
		}
	})
}

func TestAddSearchResultMetadataWaitLongerTimeoutSucceedsAt90Seconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, _, transport, id, _, _ := setupSearchAddTest(t, "5.3.0", nil)
		transport.metadataStarted = time.Now()
		transport.metadataReadyAfter = 90 * time.Second

		if err := app.AddSearchResultWithOptions(id, AddTorrentOptions{MetadataTimeout: 120 * time.Second}); err != nil {
			t.Fatalf("AddSearchResultWithOptions(2m): %v", err)
		}
		if elapsed := time.Since(transport.metadataStarted); elapsed != 90*time.Second {
			t.Fatalf("metadata wait elapsed = %s, want 90s", elapsed)
		}
		if len(transport.addForms) != 1 {
			t.Fatalf("add requests = %d, want one after metadata became ready", len(transport.addForms))
		}
		if elapsed := transport.addTimes[0].Sub(transport.metadataStarted); elapsed != 90*time.Second {
			t.Fatalf("add request at %s, want 90s", elapsed)
		}
		if len(transport.metadataReplies) < 2 ||
			transport.metadataReplies[0] != http.StatusAccepted ||
			transport.metadataReplies[len(transport.metadataReplies)-1] != http.StatusOK {
			t.Fatalf("metadata statuses = %v, want 202 polls ending in 200", transport.metadataReplies)
		}
	})
}

func TestAddSearchResultMetadataTimeoutErrorsAreSafe(t *testing.T) {
	t.Run("HTTP error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			app, _, transport, id, _, _ := setupSearchAddTest(t, "5.3.0", []int{http.StatusInternalServerError})
			transport.metadataBody = `{"error":"https://search.example/private?apikey=secret"}`
			err := app.AddSearchResult(id)
			if err == nil {
				t.Fatal("AddSearchResult unexpectedly succeeded on HTTP 500")
			}
			text := err.Error()
			for _, want := range []string{
				"http error: 500", "phase=metadata", "outcome=http_error",
				"elapsed=0s", "timeout=1m0s", "polls=1", "status=500",
			} {
				if !strings.Contains(text, want) {
					t.Errorf("HTTP error diagnostic %q missing %q", text, want)
				}
			}
			for _, secret := range []string{"search.example", "apikey", "secret", "https://"} {
				if strings.Contains(text, secret) {
					t.Errorf("HTTP error diagnostic %q leaked %q", text, secret)
				}
			}
			var httpErr *HTTPError
			if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusInternalServerError {
				t.Errorf("errors.As HTTPError = %v, want status 500", err)
			}
			if len(transport.addForms) != 0 {
				t.Fatalf("add requests = %d, want zero", len(transport.addForms))
			}
		})
	})

	t.Run("unexpected status", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			app, _, transport, id, _, _ := setupSearchAddTest(t, "5.3.0", []int{http.StatusNoContent})
			err := app.AddSearchResult(id)
			if err == nil || !strings.Contains(err.Error(), "unexpected metadata HTTP status 204") {
				t.Fatalf("unexpected status error = %v, want status explanation", err)
			}
			text := err.Error()
			for _, want := range []string{
				"phase=metadata", "outcome=unexpected_status", "status=204", "elapsed=0s", "timeout=1m0s",
			} {
				if !strings.Contains(text, want) {
					t.Errorf("unexpected status diagnostic %q missing %q", text, want)
				}
			}
			if len(transport.addForms) != 0 {
				t.Fatalf("add requests = %d, want zero", len(transport.addForms))
			}
		})
	})

	t.Run("transport error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			app, _, transport, id, _, _ := setupSearchAddTest(t, "5.3.0", nil)
			transport.metadataErr = &url.Error{
				Op:  "Post",
				URL: "https://user:pass@qbt.example/api/v2/torrents/fetchMetadata?token=secret",
				Err: errors.New("dial failed"),
			}
			err := app.AddSearchResult(id)
			if err == nil {
				t.Fatal("AddSearchResult unexpectedly succeeded on transport failure")
			}
			text := err.Error()
			for _, want := range []string{
				"metadata request failed", "phase=metadata", "outcome=request_failed",
				"elapsed=0s", "timeout=1m0s", "polls=1",
			} {
				if !strings.Contains(text, want) {
					t.Errorf("transport diagnostic %q missing %q", text, want)
				}
			}
			for _, secret := range []string{"qbt.example", "user", "pass", "token", "https://"} {
				if strings.Contains(text, secret) {
					t.Errorf("transport diagnostic %q leaked %q", text, secret)
				}
			}
			if len(transport.addForms) != 0 {
				t.Fatalf("add requests = %d, want zero", len(transport.addForms))
			}
		})
	})
}

func TestAddSearchResultMetadataWaitRespectsParentDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, _, transport, id, _, _ := setupSearchAddTest(t, "5.3.0", nil)
		transport.metadataStarted = time.Now()
		transport.metadataReadyAfter = 90 * time.Second
		parent, cancel := context.WithTimeout(app.context(), 5*time.Second)
		defer cancel()
		app.Ctx = parent
		started := time.Now()

		err := app.AddSearchResultWithOptions(id, AddTorrentOptions{MetadataTimeout: 120 * time.Second})
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("parent deadline error = %v, want context deadline", err)
		}
		text := err.Error()
		for _, want := range []string{
			"phase=metadata", "outcome=parent_timeout", "elapsed=5s", "timeout=2m0s",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("parent deadline diagnostic %q missing %q", text, want)
			}
		}
		if elapsed := time.Since(started); elapsed != 5*time.Second {
			t.Fatalf("parent deadline elapsed = %s, want 5s", elapsed)
		}
		if len(transport.addForms) != 0 {
			t.Fatalf("add requests = %d, want zero after parent deadline", len(transport.addForms))
		}
	})
}

func TestAddSearchResultMetadataWaitDistinguishesHTTPTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, _, transport, id, _, _ := setupSearchAddTest(t, "5.3.0", nil)
		app.client.httpTimeouts.request = 15 * time.Second
		transport.metadataHang = true
		started := time.Now()

		err := app.AddSearchResultWithOptions(id, AddTorrentOptions{MetadataTimeout: 120 * time.Second})
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("HTTP timeout error = %v, want context deadline", err)
		}
		text := err.Error()
		for _, want := range []string{
			"phase=metadata", "outcome=http_timeout", "elapsed=15s", "timeout=2m0s", "polls=1",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("HTTP timeout diagnostic %q missing %q", text, want)
			}
		}
		if elapsed := time.Since(started); elapsed != 15*time.Second {
			t.Fatalf("HTTP timeout elapsed = %s, want 15s (shorter than metadata wait)", elapsed)
		}
		if len(transport.addForms) != 0 {
			t.Fatalf("add requests = %d, want zero after HTTP timeout", len(transport.addForms))
		}
	})
}
