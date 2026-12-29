package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	gcsReadOnlyScope  = "https://www.googleapis.com/auth/devstorage.read_only"
	gcsReadWriteScope = "https://www.googleapis.com/auth/devstorage.read_write"
	gcsDefaultBaseURL = "https://storage.googleapis.com"
	maxJSONObjectSize = 16 << 20
)

var (
	errNotFound           = errors.New("GCS object not found")
	errNotModified        = errors.New("GCS object not modified")
	errPreconditionFailed = errors.New("GCS precondition failed")
)

type objectMeta struct {
	Name        string
	Generation  int64
	ETag        string
	TimeCreated time.Time
	Size        int64
}

type gcsClient struct {
	hc      *http.Client
	baseURL string
	bucket  string
}

func newGCSClient(ctx context.Context, bucket, scope string) (*gcsClient, error) {
	if bucket == "" {
		return nil, errors.New("set INDEX_BUCKET to the Cloud Storage bucket name")
	}
	baseHTTP := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, baseHTTP)
	hc, err := google.DefaultClient(ctx, scope)
	if err != nil {
		return nil, fmt.Errorf("find Cloud Storage credentials: %w", err)
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &gcsClient{
		hc:      hc,
		baseURL: gcsDefaultBaseURL,
		bucket:  bucket,
	}, nil
}

type gcsObjectJSON struct {
	Name        string    `json:"name"`
	Generation  string    `json:"generation"`
	ETag        string    `json:"etag"`
	TimeCreated time.Time `json:"timeCreated"`
	Size        string    `json:"size"`
}

func (j gcsObjectJSON) toMeta() (objectMeta, error) {
	var gen, size int64
	var err error
	if j.Generation != "" {
		gen, err = strconv.ParseInt(j.Generation, 10, 64)
		if err != nil {
			return objectMeta{}, fmt.Errorf("parse GCS generation %q: %w", j.Generation, err)
		}
	}
	if j.Size != "" {
		size, err = strconv.ParseInt(j.Size, 10, 64)
		if err != nil {
			return objectMeta{}, fmt.Errorf("parse GCS size %q: %w", j.Size, err)
		}
	}
	return objectMeta{
		Name:        j.Name,
		Generation:  gen,
		ETag:        j.ETag,
		TimeCreated: j.TimeCreated,
		Size:        size,
	}, nil
}

func (c *gcsClient) objectURL(name string) string {
	return fmt.Sprintf("%s/storage/v1/b/%s/o/%s",
		strings.TrimRight(c.baseURL, "/"),
		url.PathEscape(c.bucket),
		url.PathEscape(name),
	)
}

func (c *gcsClient) stat(ctx context.Context, name string) (objectMeta, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.objectURL(name), nil)
	if err != nil {
		return objectMeta{}, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return objectMeta{}, fmt.Errorf("stat GCS object %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return objectMeta{}, errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return objectMeta{}, fmt.Errorf("stat GCS object %s: HTTP %d", name, resp.StatusCode)
	}
	var raw gcsObjectJSON
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&raw); err != nil {
		return objectMeta{}, fmt.Errorf("decode GCS metadata for %s: %w", name, err)
	}
	return raw.toMeta()
}

func (c *gcsClient) get(ctx context.Context, name, ifNoneMatch string) ([]byte, objectMeta, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.objectURL(name)+"?alt=media", nil)
	if err != nil {
		return nil, objectMeta{}, err
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, objectMeta{}, fmt.Errorf("read GCS object %s: %w", name, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotFound:
		return nil, objectMeta{}, errNotFound
	case http.StatusNotModified:
		return nil, objectMeta{}, errNotModified
	case http.StatusOK:
	default:
		return nil, objectMeta{}, fmt.Errorf("read GCS object %s: HTTP %d", name, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONObjectSize+1))
	if err != nil {
		return nil, objectMeta{}, fmt.Errorf("read GCS object %s body: %w", name, err)
	}
	if len(data) > maxJSONObjectSize {
		return nil, objectMeta{}, fmt.Errorf("GCS object %s exceeds size limit", name)
	}
	meta, err := metaFromHeaders(name, resp.Header, int64(len(data)))
	if err != nil {
		return nil, objectMeta{}, err
	}
	return data, meta, nil
}

func (c *gcsClient) getStream(ctx context.Context, name string, dst io.Writer) (objectMeta, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.objectURL(name)+"?alt=media", nil)
	if err != nil {
		return objectMeta{}, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return objectMeta{}, fmt.Errorf("download GCS object %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return objectMeta{}, errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return objectMeta{}, fmt.Errorf("download GCS object %s: HTTP %d", name, resp.StatusCode)
	}
	n, err := io.Copy(dst, resp.Body)
	if err != nil {
		return objectMeta{}, fmt.Errorf("stream GCS object %s: %w", name, err)
	}
	return metaFromHeaders(name, resp.Header, n)
}

func metaFromHeaders(name string, h http.Header, size int64) (objectMeta, error) {
	var gen int64
	if raw := h.Get("X-Goog-Generation"); raw != "" {
		var err error
		gen, err = strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return objectMeta{}, fmt.Errorf("parse X-Goog-Generation %q: %w", raw, err)
		}
	}
	return objectMeta{
		Name:       name,
		Generation: gen,
		ETag:       h.Get("ETag"),
		Size:       size,
	}, nil
}

func (c *gcsClient) put(ctx context.Context, name, contentType string, body io.Reader, size int64, ifGenerationMatch *int64) (objectMeta, error) {
	q := url.Values{}
	q.Set("uploadType", "media")
	q.Set("name", name)
	if ifGenerationMatch != nil {
		q.Set("ifGenerationMatch", strconv.FormatInt(*ifGenerationMatch, 10))
	}
	endpoint := fmt.Sprintf("%s/upload/storage/v1/b/%s/o?%s",
		strings.TrimRight(c.baseURL, "/"),
		url.PathEscape(c.bucket),
		q.Encode(),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return objectMeta{}, err
	}
	req.Header.Set("Content-Type", contentType)
	if size >= 0 {
		req.ContentLength = size
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return objectMeta{}, fmt.Errorf("upload GCS object %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPreconditionFailed {
		return objectMeta{}, errPreconditionFailed
	}
	if resp.StatusCode != http.StatusOK {
		return objectMeta{}, fmt.Errorf("upload GCS object %s: HTTP %d", name, resp.StatusCode)
	}
	var raw gcsObjectJSON
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&raw); err != nil {
		return objectMeta{}, fmt.Errorf("decode GCS upload response for %s: %w", name, err)
	}
	return raw.toMeta()
}

func (c *gcsClient) delete(ctx context.Context, name string, ifGenerationMatch *int64) error {
	endpoint := c.objectURL(name)
	if ifGenerationMatch != nil {
		endpoint += "?ifGenerationMatch=" + strconv.FormatInt(*ifGenerationMatch, 10)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("delete GCS object %s: %w", name, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return nil
	case http.StatusNotFound:
		return errNotFound
	case http.StatusPreconditionFailed:
		return errPreconditionFailed
	default:
		return fmt.Errorf("delete GCS object %s: HTTP %d", name, resp.StatusCode)
	}
}

func (c *gcsClient) list(ctx context.Context, prefix string) ([]objectMeta, error) {
	var all []objectMeta
	pageToken := ""
	for {
		q := url.Values{}
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint := fmt.Sprintf("%s/storage/v1/b/%s/o?%s",
			strings.TrimRight(c.baseURL, "/"),
			url.PathEscape(c.bucket),
			q.Encode(),
		)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			return nil, fmt.Errorf("list GCS prefix %s: %w", prefix, err)
		}
		var page struct {
			Items         []gcsObjectJSON `json:"items"`
			NextPageToken string          `json:"nextPageToken"`
		}
		status := resp.StatusCode
		var decErr error
		if status == http.StatusOK {
			decErr = json.NewDecoder(io.LimitReader(resp.Body, maxJSONObjectSize)).Decode(&page)
		}
		resp.Body.Close()
		if status != http.StatusOK {
			return nil, fmt.Errorf("list GCS prefix %s: HTTP %d", prefix, status)
		}
		if decErr != nil {
			return nil, fmt.Errorf("decode GCS list for %s: %w", prefix, decErr)
		}
		for _, item := range page.Items {
			meta, err := item.toMeta()
			if err != nil {
				return nil, err
			}
			all = append(all, meta)
		}
		if page.NextPageToken == "" {
			return all, nil
		}
		pageToken = page.NextPageToken
	}
}
