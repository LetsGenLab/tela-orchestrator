package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var jobIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
var modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,191}$`)

type jobRequest struct {
	ID         string                     `json:"job_id"`
	Type       string                     `json:"type"`
	Callback   string                     `json:"callback_url"`
	Inputs     []string                   `json:"inputs"`
	FirstFrame string                     `json:"first_frame"`
	LastFrame  string                     `json:"last_frame"`
	Params     map[string]json.RawMessage `json:"params"`
}

type jobView struct {
	ID             string   `json:"job_id"`
	Type           string   `json:"type"`
	Status         string   `json:"status"`
	Error          string   `json:"error,omitempty"`
	Artifact       string   `json:"artifact_url,omitempty"`
	NativeArtifact string   `json:"native_artifact_path,omitempty"`
	ElapsedS       *float64 `json:"elapsed_s,omitempty"`
	CompletedAt    *int64   `json:"completed_at,omitempty"`
}

type job struct {
	jobView
	Generation       string `json:"generation"`
	TelaID           string `json:"tela_id,omitempty"`
	Callback         string `json:"callback_url"`
	CallbackAttempts int    `json:"callback_attempts,omitempty"`
	Notified         bool   `json:"notified,omitempty"`
	DirectArtifact   bool   `json:"direct_artifact,omitempty"`
}

func (j job) terminal() bool {
	return j.Status == "completed" || j.Status == "failed" || j.Status == "submission_unknown"
}

func (j job) artifactFile() (name, mediaType string) {
	if j.Type == "image" {
		return "artifact.png", "image/png"
	}
	return "artifact.mp4", "video/mp4"
}

func (s *service) jobDir(id string) string {
	return filepath.Join(s.root, "jobs", id)
}

func (s *service) loadJob(id string) (job, error) {
	var j job
	if !jobIDPattern.MatchString(id) {
		return j, os.ErrNotExist
	}
	data, err := os.ReadFile(filepath.Join(s.jobDir(id), "job.json"))
	if err != nil {
		return j, err
	}
	if err := json.Unmarshal(data, &j); err != nil {
		return j, err
	}
	if j.ID != id || j.Generation == "" || (j.TelaID != "" && !jobIDPattern.MatchString(j.TelaID)) {
		return j, errors.New("invalid job record")
	}
	return j, nil
}

func atomicWrite(dir, name string, write func(io.Writer) error) error {
	temp, err := os.CreateTemp(dir, ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	writeErr := write(temp)
	closeErr := temp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(temp.Name(), filepath.Join(dir, name))
}

func (s *service) saveJob(j job) error {
	return atomicWrite(s.jobDir(j.ID), "job.json", func(w io.Writer) error {
		return json.NewEncoder(w).Encode(j)
	})
}

// Only pass render settings. All filesystem inputs are resolved by the service.
const renderParams = " prompt model negative_prompt prompt_neg size width height frames seconds seed steps cfg guidance_scale sampler audio crf pix_fmt quant remake pins keyframe_until window_frames window_overlap window_rope window_blend vram_budget gpu_limit "

var dispatchIDPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func (s *service) registerVideoWatch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID       string `json:"job_id"`
		NativeID string `json:"native_id"`
		Callback string `json:"callback_url"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || decoder.Decode(new(any)) != io.EOF || !dispatchIDPattern.MatchString(req.ID) || !strings.HasPrefix(req.NativeID, "vid_") || !jobIDPattern.MatchString(req.NativeID) {
		fail(w, 400, "invalid direct video watch")
		return
	}
	callback, err := httpURL(req.Callback)
	if err != nil || callback.Query().Get("machine") != "1" {
		fail(w, 400, "invalid Machine callback URL")
		return
	}
	j := job{
		jobView:    jobView{ID: req.ID, Type: "video", Status: "queued"},
		Generation: randomID(), Callback: req.Callback, TelaID: req.NativeID, DirectArtifact: true,
	}
	dir := s.jobDir(j.ID)
	s.mu.Lock()
	err = os.Mkdir(dir, 0700)
	if errors.Is(err, os.ErrExist) {
		existing, readErr := s.loadJob(j.ID)
		s.mu.Unlock()
		if readErr != nil || !existing.DirectArtifact || existing.TelaID != j.TelaID || existing.Callback != j.Callback {
			fail(w, http.StatusConflict, "direct video watch identity differs")
			return
		}
		respond(w, 200, existing.jobView)
		return
	}
	if err == nil {
		err = s.saveJob(j)
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}
	s.mu.Unlock()
	if err != nil {
		fail(w, 500, "could not record video watch")
		return
	}
	go s.watch(j)
	respond(w, http.StatusAccepted, j.jobView)
}

// Tela validates option names and values. Preserve their order on both transports.
func normalizeVideoOptions(params map[string]json.RawMessage) error {
	var options []any
	if raw, ok := params["options"]; ok {
		if err := json.Unmarshal(raw, &options); err != nil || options == nil {
			return errors.New("params.options must be an array of strings")
		}
		for _, option := range options {
			if _, ok := option.(string); !ok {
				return errors.New("params.options must be an array of strings")
			}
		}
	}
	if raw, ok := params["latent_upscaler"]; ok {
		var value *string
		if err := json.Unmarshal(raw, &value); err != nil || value == nil {
			return errors.New("params.latent_upscaler must be a string")
		}
		encoded, err := json.Marshal(append(options, "latent-upscaler="+*value))
		if err != nil {
			return err
		}
		params["options"] = encoded
		delete(params, "latent_upscaler")
	}
	return nil
}

func (s *service) createJob(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var req jobRequest
	if err := decoder.Decode(&req); err != nil || decoder.Decode(new(any)) != io.EOF {
		fail(w, 400, "expected a single job JSON object")
		return
	}
	if !jobIDPattern.MatchString(req.ID) {
		fail(w, 400, "invalid job_id")
		return
	}
	if req.Type == "" {
		req.Type = "video"
	}
	if req.Type != "video" && req.Type != "image" {
		fail(w, 400, "type must be image or video")
		return
	}
	if _, err := httpURL(req.Callback); err != nil {
		fail(w, 400, "callback_url must be a public HTTP(S) URL")
		return
	}
	if len(req.Inputs) > 16 {
		fail(w, 400, "at most 16 inputs are allowed")
		return
	}
	if req.LastFrame != "" && req.FirstFrame == "" {
		fail(w, 400, "last_frame requires first_frame")
		return
	}
	if req.FirstFrame != "" && (req.Type != "video" || len(req.Inputs) != 0) {
		fail(w, 400, "frame inputs require a video job without reference inputs")
		return
	}
	var prompt string
	if err := json.Unmarshal(req.Params["prompt"], &prompt); err != nil || strings.TrimSpace(prompt) == "" {
		fail(w, 400, "params.prompt is required")
		return
	}
	if req.Type == "video" {
		if err := normalizeVideoOptions(req.Params); err != nil {
			fail(w, 400, err.Error())
			return
		}
	}
	for key := range req.Params {
		if req.Type == "video" && key == "options" {
			continue
		}
		if key == "" || strings.ContainsRune(key, ' ') || !strings.Contains(renderParams, " "+key+" ") {
			fail(w, 400, "unsupported Tela parameter: "+key)
			return
		}
	}
	if raw, ok := req.Params["model"]; ok {
		var model string
		if err := json.Unmarshal(raw, &model); err != nil || !modelPattern.MatchString(model) {
			fail(w, 400, "params.model must be an installed Tela model name")
			return
		}
	}

	j := job{
		jobView:    jobView{ID: req.ID, Type: req.Type, Status: "preparing"},
		Generation: randomID(), Callback: req.Callback,
	}
	dir := s.jobDir(j.ID)
	s.mu.Lock()
	err := os.Mkdir(dir, 0700)
	if errors.Is(err, os.ErrExist) {
		existing, readErr := s.loadJob(j.ID)
		s.mu.Unlock()
		if readErr != nil {
			fail(w, 500, "could not read existing job")
		} else if existing.Status == "preparing" {
			fail(w, 409, "job inputs are being prepared")
		} else {
			respond(w, http.StatusOK, existing.jobView)
		}
		return
	}
	if err == nil {
		err = s.saveJob(j)
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}
	s.mu.Unlock()
	if err != nil {
		fail(w, 500, "could not create job")
		return
	}
	prepared := false
	defer func() {
		if !prepared {
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := os.RemoveAll(dir); err != nil {
				log.Printf("job %s: remove incomplete preparation: %v", j.ID, err)
			}
		}
	}()
	var paths []string
	if len(req.Inputs) > 0 {
		paths = make([]string, 0, len(req.Inputs))
		for i, input := range req.Inputs {
			path, err := s.prepareInput(r.Context(), dir, i, input)
			if err != nil {
				fail(w, 422, fmt.Sprintf("input %d: %v", i+1, err))
				return
			}
			paths = append(paths, path)
		}
	}
	var frames videoFrames
	for i, frame := range []struct {
		input string
		path  *string
	}{{req.FirstFrame, &frames.first}, {req.LastFrame, &frames.last}} {
		if frame.input == "" {
			continue
		}
		path, err := s.prepareInput(r.Context(), dir, i, frame.input)
		if err != nil {
			fail(w, 422, fmt.Sprintf("frame %d: %v", i+1, err))
			return
		}
		*frame.path = path
	}
	j.Status = "submitting"
	if j.Type == "image" {
		j.Status = "in_progress"
	}
	if err := s.saveJob(j); err != nil {
		fail(w, 500, "could not record submission")
		return
	}
	prepared = true
	if j.Type == "image" {
		go s.renderImage(j, req.Params, paths)
		respond(w, http.StatusAccepted, j.jobView)
		return
	}
	s.submit(&j, req.Params, paths, frames)
	if err := s.saveJob(j); err != nil {
		log.Printf("job %s: save Tela submission %s: %v", j.ID, j.TelaID, err)
		fail(w, 500, "could not record Tela response")
		return
	}
	go s.watch(j)
	respond(w, http.StatusAccepted, j.jobView)
}

func (s *service) submit(j *job, params map[string]json.RawMessage, refs []string, frames videoFrames) {
	// The submission can outlive the caller's connection once the inputs are ready.
	ctx, cancel := context.WithTimeout(s.ctx, 45*time.Second)
	defer cancel()
	resp, err := s.telaRender(ctx, "/v1/videos", params, refs, frames)
	if err != nil {
		unknownSubmission(j)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		if resp.StatusCode >= 400 && resp.StatusCode < 500 || resp.StatusCode == 503 {
			j.Status = "failed"
			j.Error = fmt.Sprintf("Tela rejected submission (HTTP %d)", resp.StatusCode)
			var result telaVideo
			if decodeTela(resp, &result) == nil && result.Error.Message != "" {
				j.Error = result.Error.Message
			}
		} else {
			unknownSubmission(j)
		}
		return
	}
	var result telaVideo
	if err := decodeTela(resp, &result); err != nil || !jobIDPattern.MatchString(result.ID) {
		unknownSubmission(j)
		return
	}
	j.TelaID = result.ID
	j.Status = "queued"
}

func unknownSubmission(j *job) {
	j.Status = "submission_unknown"
	j.Error = "could not confirm whether Tela accepted the job"
}

func (s *service) getJob(w http.ResponseWriter, r *http.Request) {
	j, ok := s.readJob(w, r)
	if ok {
		respond(w, 200, j.jobView)
	}
}

func (s *service) readJob(w http.ResponseWriter, r *http.Request) (job, bool) {
	j, err := s.loadJob(r.PathValue("id"))
	if errors.Is(err, os.ErrNotExist) {
		fail(w, 404, "job not found")
	} else if err != nil {
		fail(w, 500, "could not read job")
	}
	return j, err == nil
}

func (s *service) getArtifact(w http.ResponseWriter, r *http.Request) {
	j, ok := s.readJob(w, r)
	if !ok {
		return
	}
	if j.Status != "completed" {
		fail(w, 409, "artifact is not ready")
		return
	}
	if j.DirectArtifact {
		fail(w, http.StatusConflict, "use the native artifact path from the job receipt")
		return
	}
	name, mediaType := j.artifactFile()
	w.Header().Set("Content-Type", mediaType)
	http.ServeFile(w, r, filepath.Join(s.jobDir(j.ID), name))
}

func (s *service) deleteJob(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := r.PathValue("id")
	j, err := s.loadJob(id)
	if errors.Is(err, os.ErrNotExist) {
		w.WriteHeader(204)
		return
	}
	if err != nil {
		fail(w, 500, "could not read job")
		return
	}
	if !j.terminal() {
		fail(w, 409, "job is still active")
		return
	}
	if j.TelaID != "" {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		if err := s.removeTelaJob(ctx, j.TelaID); err != nil {
			fail(w, 502, "could not clean up Tela job")
			return
		}
	}
	if err := os.RemoveAll(s.jobDir(id)); err != nil {
		fail(w, 500, "could not clean up workspace")
		return
	}
	w.WriteHeader(204)
}

func (s *service) resume() error {
	entries, err := os.ReadDir(filepath.Join(s.root, "jobs"))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !jobIDPattern.MatchString(entry.Name()) {
			continue
		}
		j, err := s.loadJob(entry.Name())
		switch {
		case errors.Is(err, os.ErrNotExist) || err == nil && j.Status == "preparing":
			if err := os.RemoveAll(s.jobDir(entry.Name())); err != nil {
				return err
			}
			continue
		case err != nil:
			return fmt.Errorf("read job %s: %w", entry.Name(), err)
		case j.Status == "submitting" || j.Type == "image" && j.Status == "in_progress":
			name, _ := j.artifactFile()
			if _, err := os.Stat(filepath.Join(s.jobDir(j.ID), name)); err == nil {
				complete(&j)
			} else if errors.Is(err, os.ErrNotExist) {
				unknownSubmission(&j)
			} else {
				return err
			}
			if err := s.saveJob(j); err != nil {
				return err
			}
		}
		if !j.terminal() || j.callbackPending() {
			go s.watch(j)
		}
	}
	return nil
}

type telaVideo struct {
	ID          string   `json:"id"`
	Status      string   `json:"status"`
	ElapsedS    *float64 `json:"elapsed_s"`
	CompletedAt *int64   `json:"completed_at"`
	Error       struct {
		Message string `json:"message"`
	} `json:"error"`
}

func decodeTela(resp *http.Response, result *telaVideo) error {
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(result)
}

func (s *service) telaRequest(ctx context.Context, method, suffix string, body []byte) (*http.Response, error) {
	return s.telaHTTP(ctx, method, "/v1/videos"+suffix, body)
}

func (s *service) telaHTTP(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.telaURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.telaKey != "" && strings.HasPrefix(path, "/v1/") {
		req.Header.Set("Authorization", "Bearer "+s.telaKey)
	}
	return s.tela.Do(req)
}

func (s *service) removeTelaJob(ctx context.Context, id string) error {
	resp, err := s.telaRequest(ctx, http.MethodDelete, "/"+id, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 204 && resp.StatusCode != 404 {
		return fmt.Errorf("Tela cleanup returned HTTP %d", resp.StatusCode)
	}
	return nil
}
