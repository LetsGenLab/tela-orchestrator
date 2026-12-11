package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const maxCallbackAttempts = 1 + 3 // Initial delivery plus three retries.

func (j job) callbackPending() bool {
	return !j.Notified && j.CallbackAttempts < maxCallbackAttempts
}

func (s *service) watch(j job) {
	for !j.terminal() && s.ctx.Err() == nil {
		if j.Status == "awaiting_submission" {
			current, err := s.loadJob(j.ID)
			if errors.Is(err, os.ErrNotExist) || err == nil && current.Generation != j.Generation {
				return
			}
		}
		next := j
		if err := s.poll(&next); err != nil {
			if s.ctx.Err() == nil {
				log.Printf("job %s: %v", j.ID, err)
			}
		} else if next.jobView != j.jobView {
			if err := s.saveWatchStatus(j, next); errors.Is(err, os.ErrNotExist) {
				return
			} else if err != nil {
				log.Printf("job %s: save status: %v", j.ID, err)
			} else {
				j = next
				if j.terminal() && j.ElapsedS != nil {
					log.Printf("job %s: Tela video %s status=%s elapsed_s=%.3f", j.ID, j.TelaID, j.Status, *j.ElapsedS)
				}
			}
		}
		if !j.terminal() && !wait(s.ctx, time.Second) {
			return
		}
	}
	for s.ctx.Err() == nil {
		current, reserved, err := s.reserveCallback(j)
		if err != nil {
			log.Printf("job %s: save callback attempt: %v", j.ID, err)
		} else if !reserved {
			return
		} else if err := s.notify(current); err != nil {
			log.Printf("job %s: callback delivery failed (attempt %d/%d): %v", j.ID, current.CallbackAttempts, maxCallbackAttempts, err)
		} else if err := s.markNotified(current); err != nil {
			log.Printf("job %s: save callback delivery: %v", j.ID, err)
		} else {
			return
		}
		if reserved && current.CallbackAttempts >= maxCallbackAttempts {
			log.Printf("job %s: callback attempts exhausted", j.ID)
			return
		}
		if !wait(s.ctx, 30*time.Second) {
			return
		}
	}
}

func (s *service) saveWatchStatus(previous, next job) error {
	if previous.Status == "awaiting_submission" {
		s.mu.Lock()
		defer s.mu.Unlock()
		current, err := s.loadJob(previous.ID)
		if err != nil {
			return err
		}
		if current.Generation != previous.Generation {
			return os.ErrNotExist
		}
	}
	return s.saveJob(next)
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *service) poll(j *job) error {
	if j.TelaID == "" {
		return errors.New("missing Tela job ID")
	}
	if !j.DirectArtifact {
		if _, err := os.Stat(filepath.Join(s.jobDir(j.ID), "artifact.mp4")); err == nil {
			// A previous attempt may have saved the artifact before saving job.json.
			if result, _, err := s.telaStatus(j.TelaID); err == nil && result.Status == "completed" {
				j.ElapsedS = result.ElapsedS
			}
			complete(j)
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	result, found, err := s.telaStatus(j.TelaID)
	if err != nil {
		return err
	}
	if !found && j.Status == "awaiting_submission" {
		return nil
	}
	if j.DirectArtifact && (!found || result.ID != j.TelaID) {
		return errors.New("Tela job status is unavailable")
	}
	if !found {
		j.Status = "failed"
		j.Error = "Tela job no longer exists"
		return nil
	}
	if j.DirectArtifact && result.RenderStartedMs != nil && result.RenderEndedMs != nil &&
		*result.RenderEndedMs >= *result.RenderStartedMs {
		j.RenderStartedMs, j.RenderEndedMs = result.RenderStartedMs, result.RenderEndedMs
	}
	switch result.Status {
	case "queued", "in_progress":
		j.Status = result.Status
	case "failed":
		j.Status = "failed"
		j.Error = result.Error.Message
		j.ElapsedS = result.ElapsedS
	case "completed":
		j.ElapsedS = result.ElapsedS
		if j.DirectArtifact {
			// Only the GPU host serves this artifact. The watcher keeps its path.
			j.NativeArtifact = "/v1/videos/" + j.TelaID + "/content"
			complete(j)
			return nil
		}
		found, err := s.saveArtifact(j.ID, j.TelaID)
		if err != nil {
			return err
		}
		if !found {
			j.Status = "failed"
			j.Error = "Tela artifact no longer exists"
			return nil
		}
		complete(j)
	default:
		return errors.New("unrecognized Tela job status")
	}
	return nil
}

func (s *service) telaStatus(id string) (telaVideo, bool, error) {
	var result telaVideo
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	resp, err := s.telaRequest(ctx, http.MethodGet, "/"+id, nil)
	if err != nil {
		return result, false, fmt.Errorf("poll Tela: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return result, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return result, false, fmt.Errorf("Tela status returned HTTP %d", resp.StatusCode)
	}
	if err := decodeTela(resp, &result); err != nil {
		return result, false, fmt.Errorf("decode Tela status: %w", err)
	}
	return result, true, nil
}

func complete(j *job) {
	j.Status = "completed"
	j.Artifact = "/jobs/" + j.ID + "/artifact"
}

func (s *service) saveArtifact(id, telaID string) (bool, error) {
	resp, err := s.telaRequest(s.ctx, http.MethodGet, "/"+telaID+"/content", nil)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 || resp.StatusCode == 410 {
		return false, nil
	}
	if resp.StatusCode != 200 {
		return false, fmt.Errorf("Tela artifact returned HTTP %d", resp.StatusCode)
	}
	err = atomicWrite(s.jobDir(id), "artifact.mp4", func(dst io.Writer) error {
		n, err := io.Copy(dst, resp.Body)
		if err == nil && n == 0 {
			return errors.New("Tela returned an empty artifact")
		}
		return err
	})
	return err == nil, err
}

func (s *service) reserveCallback(previous job) (job, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.loadJob(previous.ID)
	if errors.Is(err, os.ErrNotExist) {
		return current, false, nil
	}
	if err != nil {
		return current, false, err
	}
	if current.Generation != previous.Generation || !current.terminal() || !current.callbackPending() {
		return current, false, nil
	}
	// Persist the attempt before sending so a restart cannot reset the limit.
	current.CallbackAttempts++
	if err := s.saveJob(current); err != nil {
		return current, false, err
	}
	return current, true, nil
}

func (s *service) notify(j job) error {
	body, _ := json.Marshal(map[string]string{"job_id": j.ID})
	req, err := http.NewRequestWithContext(s.ctx, http.MethodPost, j.Callback, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid callback URL")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.callback.Do(req)
	if err != nil {
		// HTTP client errors can include callback URL credentials in the query.
		var dnsError *net.DNSError
		var networkError net.Error
		if errors.As(err, &networkError) && networkError.Timeout() {
			return errors.New("callback HTTP request timed out")
		}
		if errors.As(err, &dnsError) {
			return errors.New("callback hostname lookup failed")
		}
		return errors.New("could not reach callback endpoint")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("endpoint returned HTTP %d", resp.StatusCode)
	}
	var ack struct {
		Status string `json:"status"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&ack) == nil && ack.Status == "pending" {
		return errors.New("callback receiver is still waiting for a terminal job")
	}
	return nil
}

func (s *service) markNotified(j job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.loadJob(j.ID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.Generation != j.Generation || current.Notified {
		return nil
	}
	current.Notified = true
	return s.saveJob(current)
}
