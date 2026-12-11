package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"
)

func (s *service) renderImage(j job, params map[string]json.RawMessage, refs []string) {
	path := "/v1/images/generations"
	if len(refs) > 0 {
		path = "/v1/images/edits"
	}
	params["response_format"] = json.RawMessage(`"b64_json"`)
	params["output_format"] = json.RawMessage(`"png"`)
	resp, err := s.telaRender(s.ctx, path, params, refs, videoFrames{})
	if err != nil {
		unknownSubmission(&j)
	} else {
		err = s.saveImage(&j, resp)
		resp.Body.Close()
		if err != nil {
			j.Status, j.Error = "failed", err.Error()
		} else {
			complete(&j)
		}
	}
	// Retry storing the result if the workspace is temporarily unwritable.
	for {
		if err := s.saveJob(j); err == nil {
			s.watch(j)
			return
		} else {
			log.Printf("job %s: save image result: %v", j.ID, err)
		}
		if !wait(s.ctx, time.Second) {
			return
		}
	}
}

func (s *service) saveImage(j *job, resp *http.Response) error {
	if resp.StatusCode != http.StatusOK {
		var result telaVideo
		if decodeTela(resp, &result) == nil && result.Error.Message != "" {
			return errors.New(result.Error.Message)
		}
		return fmt.Errorf("Tela image generation returned HTTP %d", resp.StatusCode)
	}
	var result struct {
		Data []struct {
			PNG []byte `json:"b64_json"`
		} `json:"data"`
		Tela struct {
			WallMs float64 `json:"wall_ms"`
		} `json:"tela"`
	}
	const maxImageResponse = 96 << 20
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxImageResponse)).Decode(&result); err != nil {
		return errors.New("could not decode Tela image response")
	}
	if len(result.Data) != 1 || len(result.Data[0].PNG) == 0 {
		return errors.New("Tela returned no image")
	}
	if result.Tela.WallMs > 0 {
		elapsed := result.Tela.WallMs / 1000
		j.ElapsedS = &elapsed
	}
	name, _ := j.artifactFile()
	return atomicWrite(s.jobDir(j.ID), name, func(w io.Writer) error {
		_, err := w.Write(result.Data[0].PNG)
		return err
	})
}
