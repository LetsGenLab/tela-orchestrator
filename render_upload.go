package main

import (
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
)

type videoFrames struct {
	first string
	last  string
}

func (s *service) telaRender(ctx context.Context, path string, params map[string]json.RawMessage, refs []string, frames videoFrames) (*http.Response, error) {
	if len(refs) == 0 && frames.first == "" {
		body, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		return s.telaHTTP(ctx, http.MethodPost, path, body)
	}

	body, pipe := io.Pipe()
	form := multipart.NewWriter(pipe)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.telaURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	if s.telaKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.telaKey)
	}
	// The HTTP transport owns the reader and closes it if the request ends early.
	go func() { _ = pipe.CloseWithError(writeTelaForm(form, params, refs, frames)) }()
	return s.tela.Do(req)
}

func writeTelaForm(form *multipart.Writer, params map[string]json.RawMessage, refs []string, frames videoFrames) error {
	for key, raw := range params {
		if string(raw) == "null" {
			continue
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			value = string(raw)
		}
		var repeated []string
		if raw[0] != '[' || json.Unmarshal(raw, &repeated) != nil {
			repeated = []string{value}
		}
		for _, field := range repeated {
			if err := form.WriteField(key, field); err != nil {
				return err
			}
		}
	}
	for _, ref := range refs {
		if err := writeTelaFile(form, "refs", ref); err != nil {
			return err
		}
	}
	if frames.first != "" {
		if err := writeTelaFile(form, "first_frame", frames.first); err != nil {
			return err
		}
	}
	if frames.last != "" {
		if err := writeTelaFile(form, "last_frame", frames.last); err != nil {
			return err
		}
	}
	return form.Close()
}

func writeTelaFile(form *multipart.Writer, field, path string) error {
	part, err := form.CreateFormFile(field, filepath.Base(path))
	if err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = io.Copy(part, file)
	return err
}
