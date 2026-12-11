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

func (s *service) telaRender(ctx context.Context, path string, params map[string]json.RawMessage, refs []string) (*http.Response, error) {
	if len(refs) == 0 {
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
	go func() { _ = pipe.CloseWithError(writeTelaForm(form, params, refs)) }()
	return s.tela.Do(req)
}

func writeTelaForm(form *multipart.Writer, params map[string]json.RawMessage, refs []string) error {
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
		part, err := form.CreateFormFile("refs", filepath.Base(ref))
		if err != nil {
			return err
		}
		file, err := os.Open(ref)
		if err != nil {
			return err
		}
		_, err = io.Copy(part, file)
		file.Close()
		if err != nil {
			return err
		}
	}
	return form.Close()
}
