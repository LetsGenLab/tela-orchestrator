package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHealth(t *testing.T) {
	const body = `{"status":"warming_up"}`
	tela := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/health" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected Tela health request: %s %s", r.Method, r.URL.RequestURI())
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(tela.Close)
	s, err := newService(context.Background(), t.TempDir(), "secret", tela.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := s.routes()
	for _, tc := range []struct {
		method, path, token, body string
		status                    int
	}{
		{"GET", "/health", "", body, http.StatusServiceUnavailable},
		{"GET", "/health?ignored=1", "Bearer invalid", body, http.StatusServiceUnavailable},
		{"HEAD", "/health", "", "", http.StatusServiceUnavailable},
		{"POST", "/health", "", "", http.StatusUnauthorized},
		{"GET", "/jobs/missing", "", "", http.StatusUnauthorized},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", tc.token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != tc.status || tc.status == http.StatusServiceUnavailable &&
			(w.Body.String() != tc.body || w.Header().Get("Content-Type") != "application/json") {
			t.Errorf("%s %s returned %d %q", tc.method, tc.path, w.Code, w.Body)
		}
	}
	tela.Close()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusBadGateway {
		t.Errorf("health with Tela offline returned %d", w.Code)
	}
}

func TestWorkspaceLockIsExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	first, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if err := tryLockWorkspace(first); err != nil {
		t.Fatal(err)
	}
	second, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err := tryLockWorkspace(second); err == nil {
		t.Fatal("a second handle acquired the workspace lock")
	}
}

func TestJobLifecycle(t *testing.T) {
	const missing = "latent_upscaler 'missing_test.safetensors' not found"
	const option = "latent-upscaler=missing_test.safetensors:3+1:size=768x1344"
	var videoSubmissions atomic.Int32
	var videoArtifactReads atomic.Int32
	var videoDeletes atomic.Int32
	png := []byte("\x89PNG\r\n\x1a\nfixture")
	tela := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/videos":
			if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				var params struct {
					Options []string
					Size    string
					Steps   int
				}
				if err := json.NewDecoder(r.Body).Decode(&params); err != nil || !slices.Equal(params.Options, []string{option}) || params.Size != "384x672" || params.Steps != 4 {
					t.Errorf("unexpected JSON options: %+v (%v)", params, err)
				}
				respond(w, 400, map[string]any{"error": map[string]string{"message": missing}})
				return
			}
			videoSubmissions.Add(1)
			if videoSubmissions.Load() == 1 {
				checkTelaForm(t, r, []string{"upload bytes", "download bytes"}, false)
			} else if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Errorf("expected frame multipart: %v", err)
			} else {
				defer r.MultipartForm.RemoveAll()
				if !slices.Equal(r.MultipartForm.Value["options"], []string{"a=1", "b=2", "latent-upscaler=test.safetensors:3+1:size=768x1344"}) || r.MultipartForm.Value["latent_upscaler"] != nil {
					t.Errorf("unexpected multipart options: %v", r.MultipartForm.Value)
				}
				if len(r.MultipartForm.File["refs"]) != 0 || r.FormValue("model") != "" {
					t.Errorf("keyframes must be sent as named parts without overriding the server model: %+v", r.MultipartForm)
				}
				for field, expected := range map[string]string{"first_frame": "upload bytes", "last_frame": "download bytes"} {
					if field == "last_frame" && videoSubmissions.Load() == 2 {
						if len(r.MultipartForm.File[field]) != 0 {
							t.Error("first-only job unexpectedly has a last frame")
						}
						continue
					}
					f, _, err := r.FormFile(field)
					if err != nil {
						t.Error(err)
						continue
					}
					data, err := io.ReadAll(f)
					f.Close()
					if err != nil || string(data) != expected {
						t.Errorf("%s = %q (%v)", field, data, err)
					}
				}
			}
			respond(w, 202, map[string]string{"id": "vid_test"})
		case "GET /v1/videos/vid_test":
			respond(w, 200, map[string]any{"id": "vid_test", "status": "completed", "elapsed_s": 12.345})
		case "GET /v1/videos/vid_test/content":
			videoArtifactReads.Add(1)
			_, _ = io.WriteString(w, "MP4 fixture")
		case "DELETE /v1/videos/vid_test":
			videoDeletes.Add(1)
			w.WriteHeader(204)
		case "POST /v1/images/edits":
			checkTelaForm(t, r, []string{"upload bytes"}, true)
			respond(w, 200, map[string]any{"data": []map[string][]byte{{"b64_json": png}}, "tela": map[string]float64{"wall_ms": 11850}})
		case "POST /v1/images/generations":
			var params struct {
				ResponseFormat string `json:"response_format"`
				Model          string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&params); err != nil ||
				params.ResponseFormat != "b64_json" || params.Model != "image-model.safetensors" {
				t.Errorf("invalid image request at %s: %+v (%v)", r.URL.Path, params, err)
			}
			respond(w, 200, map[string]any{"data": []map[string][]byte{{"b64_json": png}}, "tela": map[string]float64{"wall_ms": 11850}})
		default:
			t.Errorf("unexpected Tela request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer tela.Close()

	done := make(chan string, 10)
	outbound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("outbound request contained the inbound token")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /callback":
			var data map[string]string
			if err := json.NewDecoder(r.Body).Decode(&data); err != nil || len(data) != 1 || data["job_id"] == "" {
				t.Errorf("invalid callback: %+v (%v)", data, err)
			}
			done <- data["job_id"]
			w.WriteHeader(204)
		case "GET /guide.mp4":
			_, _ = io.WriteString(w, "download bytes")
		default:
			w.WriteHeader(404)
		}
	}))
	defer outbound.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := newService(ctx, t.TempDir(), "secret", tela.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := s.routes()
	request := func(method, path, contentType, body, token string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", token)
		req.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, w.Code, status, w.Body)
		}
		return w
	}
	const key = "Bearer secret"
	request("GET", "/jobs/missing", "", "", "", 401)

	var upload bytes.Buffer
	multipartWriter := multipart.NewWriter(&upload)
	part, err := multipartWriter.CreateFormFile("file", "guide.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(part, "upload bytes")
	if err := multipartWriter.Close(); err != nil {
		t.Fatal(err)
	}
	uploaded := request("POST", "/files", multipartWriter.FormDataContentType(), upload.String(), key, 201)
	var file map[string]string
	if err := json.Unmarshal(uploaded.Body.Bytes(), &file); err != nil {
		t.Fatal(err)
	}

	makeJob := func(id, kind string, inputs []string) string {
		body, err := json.Marshal(map[string]any{
			"job_id": id, "type": kind, "callback_url": outbound.URL + "/callback?machine=1",
			"inputs": inputs, "params": map[string]string{"prompt": "Test", "model": "image-model.safetensors"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	// The real outbound transport must reject a private download before submission.
	request("POST", "/jobs", "application/json", makeJob("blocked", "", []string{outbound.URL + "/guide.mp4"}), key, 422)
	s.download, s.callback = outbound.Client(), outbound.Client()

	for _, tc := range []struct {
		id, kind, mime, artifact string
		inputs                   []string
		first, last              string
	}{
		{"video", "", "video/mp4", "MP4 fixture", []string{file["file_id"], outbound.URL + "/guide.mp4"}, "", ""},
		{"first_only", "", "video/mp4", "MP4 fixture", nil, file["file_id"], ""},
		{"first_last", "", "video/mp4", "MP4 fixture", nil, file["file_id"], outbound.URL + "/guide.mp4"},
		{"image", "image", "image/png", string(png), nil, "", ""},
		{"image_edit", "image", "image/png", string(png), []string{file["file_id"]}, "", ""},
	} {
		jobBody := makeJob(tc.id, tc.kind, tc.inputs)
		if tc.first != "" {
			var frameJob map[string]any
			if err := json.Unmarshal([]byte(jobBody), &frameJob); err != nil {
				t.Fatal(err)
			}
			frameJob["first_frame"] = tc.first
			frameJob["last_frame"] = tc.last
			frameJob["params"] = map[string]any{
				"prompt": "Test", "options": []string{"a=1", "b=2"},
				"latent_upscaler": "test.safetensors:3+1:size=768x1344",
			}
			body, err := json.Marshal(frameJob)
			if err != nil {
				t.Fatal(err)
			}
			jobBody = string(body)
		}
		jobPath := "/jobs/" + tc.id
		request("POST", "/jobs", "application/json", jobBody, key, 202)
		request("POST", "/jobs", "application/json", jobBody, key, 200)
		select {
		case id := <-done:
			if id != tc.id {
				t.Fatalf("callback for %q, want %q", id, tc.id)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no callback for %s", tc.id)
		}

		state := request("GET", jobPath, "", "", key, 200)
		var view jobView
		if err := json.Unmarshal(state.Body.Bytes(), &view); err != nil || view.Status != "completed" || view.Artifact != jobPath+"/artifact" {
			t.Fatalf("invalid completed job: %+v (%v)", view, err)
		}
		wantElapsed := 11.85
		if tc.mime == "video/mp4" {
			wantElapsed = 12.345
		}
		if view.ElapsedS == nil || *view.ElapsedS != wantElapsed {
			t.Fatalf("%s elapsed_s missing from persisted view: %s", tc.id, state.Body)
		}
		artifact := request("GET", view.Artifact, "", "", key, 200)
		if artifact.Body.String() != tc.artifact || artifact.Header().Get("Content-Type") != tc.mime {
			t.Fatalf("wrong %s artifact: %v", tc.id, artifact.Header())
		}
		if tc.id == "video" && videoArtifactReads.Load() != 1 {
			t.Fatal("legacy watcher must copy the video before notifying")
		}
		request("DELETE", jobPath, "", "", key, 204)
		request("DELETE", jobPath, "", "", key, 204)
		request("GET", jobPath, "", "", key, 404)
	}
	const prefix = `{"job_id":"missing","callback_url":"`
	body := prefix + outbound.URL + `/callback","params":{"prompt":"test","size":"384x672","steps":4,"options":["` + option + `"]}}`
	request("POST", "/jobs", "application/json", strings.Replace(body, `["`+option+`"]`, `[null]`, 1), key, 400)
	failed := request("POST", "/jobs", "application/json", body, key, 202)
	var result jobView
	if json.Unmarshal(failed.Body.Bytes(), &result) != nil || result.Status != "failed" || result.Error != missing {
		t.Fatalf("expected Tela rejection, got %s", failed.Body)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("missing failure callback")
	}
	request("DELETE", "/files/"+file["file_id"], "", "", key, 204)
	if videoSubmissions.Load() != 3 || videoDeletes.Load() != 3 {
		t.Fatalf("expected three video submissions and deletions; got %d and %d", videoSubmissions.Load(), videoDeletes.Load())
	}
}

func checkTelaForm(t *testing.T, r *http.Request, expected []string, image bool) {
	t.Helper()
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		t.Errorf("expected multipart Tela request: %v", err)
		return
	}
	defer r.MultipartForm.RemoveAll()
	files := r.MultipartForm.File["refs"]
	if len(files) != len(expected) || r.FormValue("refs") != "" || r.FormValue("prompt") != "Test" ||
		r.FormValue("model") != "image-model.safetensors" || image && r.FormValue("response_format") != "b64_json" {
		t.Errorf("unexpected Tela form fields: %v, %d refs", r.MultipartForm.Value, len(files))
		return
	}
	for i, file := range files {
		ref, err := file.Open()
		if err != nil {
			t.Error(err)
			continue
		}
		data, err := io.ReadAll(ref)
		ref.Close()
		if string(data) != expected[i] || err != nil {
			t.Errorf("reference %d = %q (%v)", i, data, err)
		}
	}
}

func TestNotifyRetriesPendingAcknowledgement(t *testing.T) {
	var attempts atomic.Int32
	outbound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "tela=attempt&sig=opaque" || r.Header.Get("Authorization") != "" {
			t.Error("callback query was altered or credentials were added")
		}
		if attempts.Add(1) == 1 {
			respond(w, http.StatusOK, map[string]any{"accepted": true, "status": "pending"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(outbound.Close)
	s, err := newService(context.Background(), t.TempDir(), "secret", "")
	if err != nil {
		t.Fatal(err)
	}
	s.callback = outbound.Client()
	j := job{jobView: jobView{ID: "video"}, Callback: outbound.URL + "/callback?tela=attempt&sig=opaque"}
	if err := s.notify(j); err == nil {
		t.Fatal("pending callback acknowledgement was accepted as terminal")
	}
	if err := s.notify(j); err != nil {
		t.Fatal(err)
	}
}

func TestCallbackRetryLimitSurvivesRestart(t *testing.T) {
	root := t.TempDir()
	var requests atomic.Int32
	cancels := make(chan context.CancelFunc, 1)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		(<-cancels)()
	}))
	t.Cleanup(receiver.Close)
	j := job{jobView: jobView{ID: "video", Status: "failed"}, Generation: "original", Callback: receiver.URL}
	// Interrupt each watcher after delivery so its next attempt runs in a new service.
	for attempt := 0; attempt <= 4; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		t.Cleanup(cancel)
		s, err := newService(ctx, root, "secret", "")
		if err != nil {
			t.Fatal(err)
		}
		s.callback = receiver.Client()
		if attempt == 0 {
			if err := os.Mkdir(s.jobDir(j.ID), 0700); err != nil {
				t.Fatal(err)
			}
			if err := s.saveJob(j); err != nil {
				t.Fatal(err)
			}
		}
		cancels <- cancel
		s.watch(j)
		cancel()
		stored, err := s.loadJob(j.ID)
		want := min(attempt+1, 4)
		if err != nil || stored.Notified || stored.CallbackAttempts != want || requests.Load() != int32(want) {
			t.Fatalf("restart %d: attempts=%d requests=%d notified=%v err=%v", attempt, stored.CallbackAttempts, requests.Load(), stored.Notified, err)
		}
	}
}

func TestDirectVideoWatchUsesRecordedNativeReceipt(t *testing.T) {
	const id = "01234567-0123-4567-abcd-0123456789ab"
	const key = "Bearer fixture-key"
	var mediaCalls atomic.Int32
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != key {
			t.Error("missing native authorization")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/videos":
			mediaCalls.Add(1)
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != "reference bytes" {
				t.Errorf("invalid proxied upload: %q (%v)", body, err)
			}
			respond(w, 202, map[string]string{"id": "vid_native_job_42"})
		case "GET /v1/videos/vid_native_job_42":
			respond(w, 200, map[string]any{"id": "vid_native_job_42", "status": "completed", "completed_at": 1780000000, "elapsed_s": 24.123})
		case "GET /v1/videos/vid_native_job_42/content":
			mediaCalls.Add(1)
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = io.WriteString(w, "MP4 bytes")
		default:
			w.WriteHeader(404)
		}
	}))
	defer native.Close()
	notified := make(chan string, 1)
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		notified <- body["job_id"]
		w.WriteHeader(204)
	}))
	defer callback.Close()

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	s, err := newService(ctx, t.TempDir(), "fixture-key", native.URL)
	if err != nil {
		t.Fatal(err)
	}
	s.callback = callback.Client()
	call := func(method, path, body, authorization string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", authorization)
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w.Body.Bytes()
	}
	call("GET", "/internal/native-auth", "", "", 401)
	call("GET", "/internal/native-auth", "", key, 204)
	call("POST", "/v1/videos", "reference bytes", "", 401)
	outputID := call("POST", "/v1/videos", "reference bytes", key, 202)
	if !bytes.Contains(outputID, []byte(`"id":"vid_native_job_42"`)) {
		t.Fatalf("proxy lost the native ID: %s", outputID)
	}
	body, err := json.Marshal(map[string]string{"job_id": id, "native_id": "vid_native_job_42", "callback_url": callback.URL + "/callback?machine=1"})
	if err != nil {
		t.Fatal(err)
	}
	call("POST", "/jobs/watch", string(body), key, 202)
	call("POST", "/jobs/watch", string(body), key, 200)
	select {
	case got := <-notified:
		if got != id {
			t.Fatalf("incorrect callback %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no callback for the registered stock Tela job")
	}
	got := call("GET", "/jobs/"+id, "", key, 200)
	if !bytes.Contains(got, []byte(`"native_artifact_path":"/v1/videos/vid_native_job_42/content"`)) {
		t.Fatalf("missing native artifact path: %s", got)
	}
	if !bytes.Contains(got, []byte(`"elapsed_s":24.123,"completed_at":1780000000`)) {
		t.Fatalf("missing exact native render boundaries: %s", got)
	}
	call("GET", "/jobs/"+id+"/artifact", "", key, 409)
	if mediaCalls.Load() != 1 {
		t.Fatal("watcher downloaded the artifact before notification")
	}
	if got := call("GET", "/v1/videos/vid_native_job_42/content", "", key, 200); string(got) != "MP4 bytes" {
		t.Fatalf("proxy did not deliver the original artifact: %s", got)
	}
	if _, err := os.Stat(filepath.Join(s.jobDir(id), "artifact.mp4")); !os.IsNotExist(err) {
		t.Fatal("direct content must not create an Orchestrator MP4")
	}
}
