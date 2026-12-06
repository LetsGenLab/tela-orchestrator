package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const maxInputBytes = 256 << 20

var (
	fileIDPattern    = regexp.MustCompile(`^file_[0-9a-f]{32}(\.[a-z0-9]{1,8})?$`)
	fileExtPattern   = regexp.MustCompile(`^\.[a-z0-9]{1,8}$`)
	errInputTooLarge = errors.New("input exceeds 256 MiB")
)

func randomID() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func mediaExtension(name, contentType string) string {
	ext := strings.ToLower(path.Ext(name))
	if fileExtPattern.MatchString(ext) {
		return ext
	}
	mediaType, _, _ := mime.ParseMediaType(contentType)
	extensions, _ := mime.ExtensionsByType(mediaType)
	if len(extensions) > 0 && fileExtPattern.MatchString(extensions[0]) {
		return extensions[0]
	}
	return ""
}

func copyInput(dst io.Writer, src io.Reader) error {
	size, err := io.Copy(dst, io.LimitReader(src, maxInputBytes+1))
	if size > maxInputBytes {
		return errInputTooLarge
	}
	if size == 0 && err == nil {
		return errors.New("empty input")
	}
	return err
}

func (s *service) upload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxInputBytes+(1<<20))
	reader, err := r.MultipartReader()
	if err != nil {
		fail(w, 400, "expected multipart/form-data with one file field")
		return
	}
	part, err := reader.NextPart()
	if err != nil || part.FormName() != "file" || part.FileName() == "" {
		fail(w, 400, "expected one file field named file")
		return
	}

	dir := filepath.Join(s.root, "files")
	temp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		fail(w, 500, "could not create upload")
		return
	}
	defer os.Remove(temp.Name())
	copyErr := copyInput(temp, part)
	closeErr := temp.Close()
	if copyErr != nil {
		var limit *http.MaxBytesError
		if errors.Is(copyErr, errInputTooLarge) || errors.As(copyErr, &limit) {
			fail(w, 413, "input exceeds 256 MiB")
		} else {
			var disk *os.PathError
			if errors.As(copyErr, &disk) {
				fail(w, 500, "could not write upload")
			} else {
				fail(w, 400, "could not read uploaded file")
			}
		}
		return
	}
	if _, err := reader.NextPart(); err != io.EOF {
		fail(w, 400, "expected exactly one file field")
		return
	}
	id := "file_" + randomID() + mediaExtension(part.FileName(), part.Header.Get("Content-Type"))
	if closeErr != nil || os.Rename(temp.Name(), filepath.Join(dir, id)) != nil {
		fail(w, 500, "could not save upload")
		return
	}
	respond(w, 201, map[string]string{"file_id": id})
}

func (s *service) deleteFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !fileIDPattern.MatchString(id) {
		fail(w, 404, "file not found")
		return
	}
	if err := os.Remove(filepath.Join(s.root, "files", id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		fail(w, 500, "could not delete file")
		return
	}
	w.WriteHeader(204)
}

func (s *service) prepareInput(ctx context.Context, dir string, index int, input string) (string, error) {
	base := filepath.Join(dir, fmt.Sprintf("input-%d", index))
	if fileIDPattern.MatchString(input) {
		dest := base + path.Ext(input)
		err := os.Link(filepath.Join(s.root, "files", input), dest)
		if errors.Is(err, os.ErrNotExist) {
			return "", errors.New("file ID not found")
		}
		return dest, err
	}

	target, err := httpURL(input)
	if err != nil {
		return "", errors.New("expected a file ID or a public HTTP(S) URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return "", errors.New("invalid input URL")
	}
	resp, err := s.download.Do(req)
	if err != nil {
		return "", errors.New("could not download from a public HTTP(S) address")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxInputBytes {
		return "", errInputTooLarge
	}
	dest := base + mediaExtension(resp.Request.URL.Path, resp.Header.Get("Content-Type"))
	file, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	copyErr := copyInput(file, resp.Body)
	return dest, errors.Join(copyErr, file.Close())
}

func httpURL(raw string) (*url.URL, error) {
	target, err := url.Parse(raw)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") ||
		target.Hostname() == "" || target.User != nil || target.Fragment != "" {
		return nil, errors.New("expected an HTTP(S) URL without credentials or fragment")
	}
	return target, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func publicClient(timeout time.Duration, redirects bool) *http.Client {
	client := &http.Client{
		Timeout:       timeout,
		Transport:     &http.Transport{DialContext: dialPublic, ForceAttemptHTTP2: true, IdleConnTimeout: time.Minute},
		CheckRedirect: noRedirect,
	}
	if redirects {
		client.CheckRedirect = func(req *http.Request, previous []*http.Request) error {
			if len(previous) >= 5 {
				return errors.New("too many redirects")
			}
			_, err := httpURL(req.URL.String())
			return err
		}
	}
	return client
}

var publicIPv6 = netip.MustParsePrefix("2000::/3")

var blockedNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("168.63.129.16/32"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
}

func publicIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() ||
		(addr.Is6() && (!publicIPv6.Contains(addr) || addr.Zone() != "")) {
		return false
	}
	for _, prefix := range blockedNetworks {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func dialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	lastErr := errors.New("host has no public IP address")
	for _, addr := range addrs {
		if !publicIP(addr) {
			continue
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}
