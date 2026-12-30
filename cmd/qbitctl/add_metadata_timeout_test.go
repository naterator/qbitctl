package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/naterator/qbitctl/internal/qbtest"
	qbt "github.com/naterator/qbitctl/pkg/client"
)

const (
	addMetadataTestID     int64 = 123456789012
	addMetadataTestSource       = "https://jackett.example/private?apikey=secret-key"
)

type addMetadataTransport struct {
	metadataCalls  int
	metadataTimes  []time.Time
	addTimes       []time.Time
	addForms       []url.Values
	legacyForms    []url.Values
	metadataStatus []int
	metadataError  bool
	readyAfter     time.Duration
	started        time.Time
	appVersion     string
}

func (s *addMetadataTransport) metadataStatusForCall(call int) int {
	if s.metadataError {
		return http.StatusInternalServerError
	}
	if len(s.metadataStatus) > 0 {
		status := s.metadataStatus[0]
		if len(s.metadataStatus) > 1 {
			s.metadataStatus = s.metadataStatus[1:]
		}
		return status
	}
	if s.readyAfter > 0 && time.Since(s.started) < s.readyAfter {
		return http.StatusAccepted
	}
	return http.StatusOK
}

func (s *addMetadataTransport) install(t *testing.T) {
	t.Helper()
	restore := qbt.SetHTTPClientFactoryForTesting(func(jar http.CookieJar) *http.Client {
		return &http.Client{Jar: jar, Transport: qbtest.RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: req}
			var body string
			switch req.URL.Path {
			case "/api/v2/auth/login":
				resp.StatusCode = http.StatusNoContent
				resp.Header.Set("Set-Cookie", "QBT_SID_8080=metadata-session; Path=/")
			case "/api/v2/app/version":
				body = "v5.3.0"
				if s.appVersion != "" {
					body = s.appVersion
				}
			case "/api/v2/app/webapiVersion":
				body = "2.16.2"
			case "/api/v2/torrents/fetchMetadata":
				if _, err := io.ReadAll(req.Body); err != nil {
					t.Errorf("read metadata form: %v", err)
				}
				s.metadataCalls++
				s.metadataTimes = append(s.metadataTimes, time.Now())
				resp.StatusCode = s.metadataStatusForCall(s.metadataCalls)
				if s.metadataError {
					body = `{"error":"plugin failed for https://jackett.example/private?apikey=secret-key"}`
				}
			case "/api/v2/torrents/add":
				mediaType, params, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
				if err != nil || mediaType != "multipart/form-data" {
					t.Errorf("add content type = %q: %v", req.Header.Get("Content-Type"), err)
					resp.StatusCode = http.StatusBadRequest
					break
				}
				values := url.Values{}
				reader := multipart.NewReader(req.Body, params["boundary"])
				for {
					part, err := reader.NextPart()
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Errorf("read multipart add: %v", err)
						break
					}
					value, readErr := io.ReadAll(part)
					_ = part.Close()
					if readErr != nil {
						t.Errorf("read multipart add field: %v", readErr)
						break
					}
					if part.FormName() != "" {
						values.Add(part.FormName(), string(value))
					}
				}
				s.addForms = append(s.addForms, values)
				s.addTimes = append(s.addTimes, time.Now())
				body = `{"success_count":1}`
			case "/api/v2/search/downloadTorrent":
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					t.Errorf("read legacy form: %v", err)
					resp.StatusCode = http.StatusBadRequest
					break
				}
				values, err := url.ParseQuery(string(raw))
				if err != nil {
					t.Errorf("parse legacy form: %v", err)
					resp.StatusCode = http.StatusBadRequest
					break
				}
				s.legacyForms = append(s.legacyForms, values)
				body = "Ok."
			case "/api/v2/auth/logout":
				resp.StatusCode = http.StatusNoContent
			default:
				t.Errorf("unexpected request path %q", req.URL.Path)
				resp.StatusCode = http.StatusNotFound
			}
			resp.Body = io.NopCloser(strings.NewReader(body))
			return resp, nil
		})}
	})
	t.Cleanup(restore)
}

func seedAddMetadataCache(t *testing.T) {
	t.Helper()
	seedAddMetadataCacheTarget(t, addMetadataTestSource, "jackett")
}

func seedAddMetadataCacheTarget(t *testing.T, resultURL, plugin string) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := qbt.SearchResultsCachePath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	cache := map[string]any{
		"version": 2,
		"searches": []any{map[string]any{
			"url":      "http://qbt.test/",
			"user":     "admin",
			"saved_at": time.Now().Unix(),
			"query":    "ubuntu",
			"results": []any{map[string]any{
				"id": addMetadataTestID, "url": resultURL, "plugin": plugin,
				"name": "Ubuntu Desktop", "size": int64(4294967296), "seeders": 15, "leechers": 3,
				"source": "jackett.example",
			}},
		}},
	}
	data, err := json.Marshal(cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertNoAddTimeoutField(t *testing.T, form url.Values) {
	t.Helper()
	for key := range form {
		if strings.Contains(strings.ToLower(key), "timeout") {
			t.Errorf("add form unexpectedly includes timeout field %q", key)
		}
	}
}

func runAddMetadataCommand(t *testing.T, extra ...string) (error, string, string) {
	t.Helper()
	root := newRootCmd()
	args := []string{"--url", "http://qbt.test", "--user", "admin", "--pass", "secret", "add", "--search-id", "123456789012"}
	args = append(args, extra...)
	root.SetArgs(args)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	err := root.ExecuteContext(t.Context())
	return err, stdout.String(), stderr.String()
}

func TestAddMetadataTimeoutFlagDefaultsAndRejectsInvalidUsesBeforeLogin(t *testing.T) {
	root := newRootCmd()
	add, _, err := root.Find([]string{"add"})
	if err != nil {
		t.Fatal(err)
	}
	flag := add.Flags().Lookup("metadata-timeout")
	if flag == nil || flag.DefValue != "1m0s" || !strings.Contains(flag.Usage, "metadata") {
		t.Fatalf("metadata-timeout flag = %#v, want default 1m0s and metadata help", flag)
	}

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "without search id",
			args: []string{"add", "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567", "--metadata-timeout", "120s"},
			want: "--metadata-timeout requires --search-id",
		},
		{
			name: "without search id or source",
			args: []string{"add", "--metadata-timeout", "120s"},
			want: "--metadata-timeout requires --search-id",
		},
		{
			name: "zero",
			args: []string{"add", "--search-id", "123456789012", "--metadata-timeout", "0s"},
			want: "metadata timeout must be between 1s and 10m0s",
		},
		{
			name: "below minimum",
			args: []string{"add", "--search-id", "123456789012", "--metadata-timeout", "500ms"},
			want: "metadata timeout must be between 1s and 10m0s",
		},
		{
			name: "negative",
			args: []string{"add", "--search-id", "123456789012", "--metadata-timeout", "-5s"},
			want: "metadata timeout must be between 1s and 10m0s",
		},
		{
			name: "above maximum",
			args: []string{"add", "--search-id", "123456789012", "--metadata-timeout", "11m"},
			want: "metadata timeout must be between 1s and 10m0s",
		},
		{
			name: "search id with source",
			args: []string{"add", "ubuntu.torrent", "--search-id", "123456789012", "--metadata-timeout", "120s"},
			want: "Provide a positive --search-id without a torrent file or link",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedAddMetadataCache(t)
			var calls int
			restore := qbt.SetHTTPClientFactoryForTesting(func(jar http.CookieJar) *http.Client {
				return &http.Client{Jar: jar, Transport: qbtest.RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					return nil, errors.New("invalid add arguments must not contact qBittorrent")
				})}
			})
			t.Cleanup(restore)
			cmd := newRootCmd()
			cmd.SetArgs(append([]string{"--url", "http://qbt.test", "--user", "admin", "--pass", "secret"}, tc.args...))
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			err := cmd.ExecuteContext(t.Context())
			var coded *qbt.CodedError
			if !errors.As(err, &coded) || coded.Code != exitBadArgs || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("invalid add returned %v, want ExitBadArgs containing %q", err, tc.want)
			}
			if calls != 0 {
				t.Fatalf("invalid add made %d qBittorrent requests", calls)
			}
		})
	}
}

func TestAddSearchIDAcceptsMetadataTimeoutFlag(t *testing.T) {
	seedAddMetadataCache(t)
	transport := &addMetadataTransport{metadataStatus: []int{http.StatusAccepted, http.StatusOK}}
	transport.install(t)

	err, stdout, stderr := runAddMetadataCommand(t, "--metadata-timeout", "2m", "--category", "linux")
	if err != nil || stdout != "" || stderr != "" {
		t.Fatalf("add with metadata timeout = %v, stdout %q, stderr %q", err, stdout, stderr)
	}
	if transport.metadataCalls != 2 || len(transport.addForms) != 1 {
		t.Fatalf("metadata calls = %d, add calls = %d, want 2 and 1", transport.metadataCalls, len(transport.addForms))
	}
	if got := transport.addForms[0].Get("category"); got != "linux" {
		t.Fatalf("add category = %q, want linux", got)
	}
	if got := transport.addForms[0].Get("urls"); got != addMetadataTestSource {
		t.Fatalf("add URL = %q, want cached source", got)
	}
}

func TestAddSearchIDIgnoresMetadataTimeoutWhenWaitSkipped(t *testing.T) {
	t.Run("cached plugin magnet", func(t *testing.T) {
		const magnet = "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Ubuntu"
		seedAddMetadataCacheTarget(t, magnet, "jackett")
		transport := &addMetadataTransport{}
		transport.install(t)

		err, stdout, stderr := runAddMetadataCommand(t, "--metadata-timeout", "120s")
		if err != nil || stdout != "" || stderr != "" {
			t.Fatalf("add with metadata timeout = %v, stdout %q, stderr %q", err, stdout, stderr)
		}
		if transport.metadataCalls != 0 || len(transport.legacyForms) != 0 {
			t.Fatalf("metadata calls = %d, legacy calls = %d, want zero",
				transport.metadataCalls, len(transport.legacyForms))
		}
		if len(transport.addForms) != 1 {
			t.Fatalf("add calls = %d, want one", len(transport.addForms))
		}
		if got := transport.addForms[0].Get("urls"); got != magnet {
			t.Fatalf("add URL = %q, want cached magnet", got)
		}
		assertNoAddTimeoutField(t, transport.addForms[0])
	})

	t.Run("cached non-plugin URL", func(t *testing.T) {
		const source = "https://download.example/plain.torrent"
		seedAddMetadataCacheTarget(t, source, "")
		transport := &addMetadataTransport{}
		transport.install(t)

		err, stdout, stderr := runAddMetadataCommand(t, "--metadata-timeout", "120s")
		if err != nil || stdout != "" || stderr != "" {
			t.Fatalf("add with metadata timeout = %v, stdout %q, stderr %q", err, stdout, stderr)
		}
		if transport.metadataCalls != 0 || len(transport.legacyForms) != 0 {
			t.Fatalf("metadata calls = %d, legacy calls = %d, want zero",
				transport.metadataCalls, len(transport.legacyForms))
		}
		if len(transport.addForms) != 1 {
			t.Fatalf("add calls = %d, want one", len(transport.addForms))
		}
		if got := transport.addForms[0].Get("urls"); got != source {
			t.Fatalf("add URL = %q, want cached URL", got)
		}
		assertNoAddTimeoutField(t, transport.addForms[0])
	})

	t.Run("legacy qBittorrent", func(t *testing.T) {
		seedAddMetadataCache(t)
		transport := &addMetadataTransport{appVersion: "v5.1.9"}
		transport.install(t)

		err, stdout, stderr := runAddMetadataCommand(t, "--metadata-timeout", "120s")
		if err != nil || stdout != "" || stderr != "" {
			t.Fatalf("add with metadata timeout = %v, stdout %q, stderr %q", err, stdout, stderr)
		}
		if transport.metadataCalls != 0 || len(transport.addForms) != 0 {
			t.Fatalf("metadata calls = %d, add calls = %d, want zero",
				transport.metadataCalls, len(transport.addForms))
		}
		if len(transport.legacyForms) != 1 {
			t.Fatalf("legacy calls = %d, want one", len(transport.legacyForms))
		}
		if got := transport.legacyForms[0].Get("torrentUrl"); got != addMetadataTestSource {
			t.Fatalf("legacy URL = %q, want cached source", got)
		}
		if got := transport.legacyForms[0].Get("pluginName"); got != "jackett" {
			t.Fatalf("legacy plugin = %q, want jackett", got)
		}
		assertNoAddTimeoutField(t, transport.legacyForms[0])
	})
}

func TestAddSearchIDMetadataFailureDiagnosticsAreSafe(t *testing.T) {
	seedAddMetadataCache(t)
	transport := &addMetadataTransport{metadataError: true}
	transport.install(t)

	err, stdout, stderr := runAddMetadataCommand(t, "--metadata-timeout", "120s")
	var exit exitError
	if !errors.As(err, &exit) || exit.code != exitActionFail {
		t.Fatalf("add metadata failure returned %v, want exit %d", err, exitActionFail)
	}
	if stdout != "" {
		t.Fatalf("failed add wrote stdout %q", stdout)
	}
	for _, want := range []string{
		"[ERROR] Failed to fetch metadata for search result 123456789012: http error: 500",
		"phase=metadata", "outcome=http_error", "elapsed=", "timeout=2m0s", "polls=1", "status=500",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("CLI failure stderr %q missing %q", stderr, want)
		}
	}
	for _, secret := range []string{"jackett.example", "secret-key", "apikey", "https://"} {
		if strings.Contains(stderr, secret) {
			t.Errorf("CLI failure stderr %q leaked %q", stderr, secret)
		}
	}
	if len(transport.addForms) != 0 {
		t.Fatalf("failed add submitted %d add requests, want zero", len(transport.addForms))
	}
}

func TestAddSearchIDMetadataTimeoutControlledTime(t *testing.T) {
	t.Run("default expires at 60 seconds", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			seedAddMetadataCache(t)
			transport := &addMetadataTransport{readyAfter: 90 * time.Second}
			transport.started = time.Now()
			transport.install(t)
			started := time.Now()

			err, stdout, stderr := runAddMetadataCommand(t)
			var exit exitError
			if !errors.As(err, &exit) || exit.code != exitActionFail {
				t.Fatalf("default add returned %v, want exit %d", err, exitActionFail)
			}
			if stdout != "" {
				t.Fatalf("timed out add wrote stdout %q", stdout)
			}
			for _, want := range []string{
				"phase=metadata", "outcome=timeout", "elapsed=1m0s", "timeout=1m0s",
			} {
				if !strings.Contains(stderr, want) {
					t.Errorf("CLI timeout stderr %q missing %q", stderr, want)
				}
			}
			if len(transport.addForms) != 0 {
				t.Fatalf("timed out CLI add submitted %d add requests, want zero", len(transport.addForms))
			}
			if elapsed := time.Since(started); elapsed != 60*time.Second {
				t.Fatalf("CLI default metadata wait elapsed = %s, want 60s", elapsed)
			}
		})
	})

	t.Run("two minute flag succeeds at 90 seconds", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			seedAddMetadataCache(t)
			transport := &addMetadataTransport{readyAfter: 90 * time.Second}
			transport.started = time.Now()
			transport.install(t)

			err, stdout, stderr := runAddMetadataCommand(t, "--metadata-timeout", "120s")
			if err != nil || stdout != "" || stderr != "" {
				t.Fatalf("add with 2m metadata timeout = %v, stdout %q, stderr %q", err, stdout, stderr)
			}
			if len(transport.addForms) != 1 {
				t.Fatalf("add calls = %d, want one", len(transport.addForms))
			}
			if elapsed := transport.addTimes[0].Sub(transport.started); elapsed != 90*time.Second {
				t.Fatalf("CLI add submitted at %s, want 90s", elapsed)
			}
		})
	})
}
