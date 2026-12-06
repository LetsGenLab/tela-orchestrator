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
	"time"
)

func (s *service) watch(j job) {
	for !j.terminal() && s.ctx.Err() == nil {
		next := j
		if err := s.poll(&next); err != nil {
			if s.ctx.Err() == nil {
				log.Printf("job %s: %v", j.ID, err)
			}
		} else if next.jobView != j.jobView {
			if err := s.saveJob(next); err != nil {
				log.Printf("job %s: save status: %v", j.ID, err)
			} else {
				j = next
			}
		}
		if !j.terminal() && !wait(s.ctx, time.Second) {
			return
		}
	}
	for s.ctx.Err() == nil && s.stillPending(j) {
		if err := s.notify(j); err != nil {
			log.Printf("job %s: callback delivery failed: %v", j.ID, err)
		} else if err := s.markNotified(j); err != nil {
			log.Printf("job %s: save callback delivery: %v", j.ID, err)
		} else {
			return
		}
		if !wait(s.ctx, 30*time.Second) {
			return
		}
	}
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
	if _, err := os.Stat(filepath.Join(s.jobDir(j.ID), "artifact.mp4")); err == nil {
		complete(j)
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	resp, err := s.telaRequest(ctx, http.MethodGet, "/"+j.TelaID, nil)
	if err != nil {
		return fmt.Errorf("poll Tela: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		j.Status = "failed"
		j.Error = "Tela job no longer exists"
		return nil
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("Tela status returned HTTP %d", resp.StatusCode)
	}
	var result telaVideo
	if err := decodeTela(resp, &result); err != nil {
		return fmt.Errorf("decode Tela status: %w", err)
	}
	switch result.Status {
	case "queued", "in_progress":
		j.Status = result.Status
	case "failed":
		j.Status = "failed"
		j.Error = result.Error.Message
	case "completed":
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

func (s *service) stillPending(previous job) bool {
	current, err := s.loadJob(previous.ID)
	return err == nil && current.Generation == previous.Generation && !current.Notified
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
		return errors.New("could not reach callback endpoint")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (s *service) markNotified(j job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stillPending(j) {
		return nil
	}
	j.Notified = true
	return s.saveJob(j)
}
