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
				if j.terminal() && j.ElapsedS != nil {
					log.Printf("job %s: Tela video %s status=%s elapsed_s=%.3f", j.ID, j.TelaID, j.Status, *j.ElapsedS)
				}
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
		// A previous attempt may have saved the artifact before saving job.json.
		if result, _, err := s.telaStatus(j.TelaID); err == nil && result.Status == "completed" {
			j.ElapsedS = result.ElapsedS
		}
		complete(j)
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	result, found, err := s.telaStatus(j.TelaID)
	if err != nil {
		return err
	}
	if !found {
		j.Status = "failed"
		j.Error = "Tela job no longer exists"
		return nil
	}
	switch result.Status {
	case "queued", "in_progress":
		j.Status = result.Status
	case "failed":
		j.Status = "failed"
		j.Error = result.Error.Message
		j.ElapsedS = result.ElapsedS
	case "completed":
		found, err := s.saveArtifact(j.ID, j.TelaID)
		if err != nil {
			return err
		}
		if !found {
			j.Status = "failed"
			j.Error = "Tela artifact no longer exists"
			j.ElapsedS = result.ElapsedS
			return nil
		}
		j.ElapsedS = result.ElapsedS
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
	if !s.stillPending(j) {
		return nil
	}
	j.Notified = true
	return s.saveJob(j)
}
