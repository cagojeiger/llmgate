// Package soniox adapts Soniox's file and transcription APIs to the gateway's
// blocking file transcription endpoint.
package soniox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"regexp"
	"strings"
	"time"

	"llmgate/internal/domain/llmtypes"
	"llmgate/internal/platform/upstream"
)

const (
	vendor           = "soniox"
	maxResponseBytes = 8 << 20
)

var resourceID = regexp.MustCompile(`^[a-fA-F0-9]{8}(-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12}$`)

type Client struct {
	baseURL      string
	apiKey       string
	http         *http.Client
	pollInterval time.Duration
}

func New(baseURL, apiKey string) *Client {
	httpClient := upstream.DefaultClient()
	// A redirect must not resend audio or the project credential.
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), apiKey: apiKey, http: httpClient, pollInterval: time.Second}
}

func (*Client) Name() string { return vendor }

func (*Client) TranscribeStream(context.Context, *llmtypes.TranscriptionRequest) (llmtypes.TranscriptionStream, error) {
	return nil, badRequest("Soniox Async requires stream=false")
}

type job struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	DurationMS int64  `json:"audio_duration_ms"`
}

func (c *Client) Transcribe(ctx context.Context, req *llmtypes.TranscriptionRequest) (*llmtypes.TranscriptionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, llmtypes.StampProvider(err, vendor)
	}
	switch strings.ToLower(req.ResponseFormat) {
	case "", "json", "text", "verbose_json":
	default:
		return nil, badRequest("Soniox Async supports json, text, and verbose_json")
	}
	if req.Temperature != nil {
		return nil, badRequest("Soniox Async does not support temperature")
	}
	if c.apiKey == "" {
		return nil, &llmtypes.Error{Kind: llmtypes.KindUpstream, Provider: vendor, Message: "Soniox Async is not configured"}
	}
	fileID, err := c.upload(ctx, req)
	if err != nil {
		return nil, err
	}
	var transcription job
	defer func() { c.cleanup(ctx, fileID, transcription.ID) }()

	input := struct {
		Model         string   `json:"model"`
		FileID        string   `json:"file_id"`
		LanguageHints []string `json:"language_hints,omitempty"`
		Context       string   `json:"context,omitempty"`
	}{Model: req.Model, FileID: fileID, Context: req.Prompt}
	if req.Language != "" {
		input.LanguageHints = []string{req.Language}
	}
	body, err := json.Marshal(input)
	if err != nil {
		return nil, upstream.LowLevelError(vendor, "encode Soniox job", err)
	}
	if err := c.request(ctx, http.MethodPost, "/transcriptions", "application/json", bytes.NewReader(body), int64(len(body)), &transcription); err != nil {
		return nil, err
	}
	if !resourceID.MatchString(transcription.ID) {
		return nil, providerError("invalid Soniox transcription ID")
	}
	path := "/transcriptions/" + transcription.ID
	if err := c.wait(ctx, path, &transcription); err != nil {
		return nil, err
	}
	var transcript struct {
		Text   *string         `json:"text"`
		Tokens json.RawMessage `json:"tokens"`
	}
	if err := c.request(ctx, http.MethodGet, path+"/transcript", "", nil, 0, &transcript); err != nil {
		return nil, err
	}
	if transcript.Text == nil || len(transcript.Tokens) == 0 || transcript.Tokens[0] != '[' {
		return nil, providerError("invalid Soniox transcript")
	}
	return &llmtypes.TranscriptionResponse{
		Text: *transcript.Text, Duration: float64(transcription.DurationMS) / 1000, SonioxTokens: transcript.Tokens,
	}, nil
}

func (c *Client) upload(ctx context.Context, req *llmtypes.TranscriptionRequest) (string, error) {
	var framing bytes.Buffer
	multipartWriter := multipart.NewWriter(&framing)
	filename := req.Filename
	if filename == "" {
		filename = "audio"
	}
	if _, err := multipartWriter.CreateFormFile("file", filename); err != nil {
		return "", badRequest("invalid Soniox upload")
	}
	headerBytes := framing.Len()
	if err := multipartWriter.Close(); err != nil {
		return "", badRequest("invalid Soniox upload")
	}
	// The gateway already owns the audio bytes. Keep only the MIME framing
	// in a second buffer while sending the upload.
	wire := framing.Bytes()
	body := io.MultiReader(bytes.NewReader(wire[:headerBytes]), bytes.NewReader(req.Audio), bytes.NewReader(wire[headerBytes:]))
	var file struct {
		ID string `json:"id"`
	}
	if err := c.request(ctx, http.MethodPost, "/files", multipartWriter.FormDataContentType(), body, int64(len(wire))+int64(len(req.Audio)), &file); err != nil {
		return "", err
	}
	if !resourceID.MatchString(file.ID) {
		return "", providerError("invalid Soniox file ID")
	}
	return file.ID, nil
}

func (c *Client) wait(ctx context.Context, path string, transcription *job) error {
	for {
		switch transcription.Status {
		case "completed":
			return nil
		case "error":
			return providerError("Soniox transcription failed")
		case "queued", "processing":
		default:
			return providerError("invalid Soniox transcription status")
		}
		timer := time.NewTimer(c.pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return transportError("wait for Soniox transcription", ctx.Err())
		case <-timer.C:
		}
		var current job
		if err := c.request(ctx, http.MethodGet, path, "", nil, 0, &current); err != nil {
			return err
		}
		if current.ID != transcription.ID {
			return providerError("unexpected Soniox transcription ID")
		}
		*transcription = current
	}
}

func (c *Client) cleanup(ctx context.Context, fileID, jobID string) {
	// Cleanup must still run when inference timed out or the caller left.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if resourceID.MatchString(jobID) {
		err := c.request(ctx, http.MethodDelete, "/transcriptions/"+jobID, "", nil, 0, nil)
		if err != nil && llmtypes.StatusCodeOf(err) != http.StatusNotFound {
			// Soniox refuses deletion of a processing job. Keep its input
			// together with the job so it is not invalidated mid-flight.
			slog.WarnContext(ctx, "Soniox job cleanup failed", "job_id", jobID, "file_id", fileID, "status", llmtypes.StatusCodeOf(err))
			return
		}
	}
	err := c.request(ctx, http.MethodDelete, "/files/"+fileID, "", nil, 0, nil)
	if err != nil && llmtypes.StatusCodeOf(err) != http.StatusNotFound {
		slog.WarnContext(ctx, "Soniox file cleanup failed", "file_id", fileID, "status", llmtypes.StatusCodeOf(err))
	}
}

func badRequest(message string) *llmtypes.Error {
	return &llmtypes.Error{Kind: llmtypes.KindBadRequest, Provider: vendor, Message: message}
}

func providerError(message string) *llmtypes.Error {
	return &llmtypes.Error{Kind: llmtypes.KindUpstream, Provider: vendor, Message: message}
}

func transportError(message string, err error) *llmtypes.Error {
	if errors.Is(err, context.Canceled) {
		return &llmtypes.Error{Kind: llmtypes.KindClientClosed, Provider: vendor, Message: "Soniox request canceled", Cause: err}
	}
	return upstream.LowLevelError(vendor, message, err)
}

func (c *Client) request(ctx context.Context, method, path, contentType string, body io.Reader, size int64, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return providerError("could not construct Soniox request")
	}
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return transportError("send Soniox request", err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		err := providerError(fmt.Sprintf("Soniox %s returned HTTP %d", method, res.StatusCode))
		err.StatusCode = res.StatusCode
		switch res.StatusCode {
		case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
			err.Kind = llmtypes.KindBadRequest
		case http.StatusTooManyRequests:
			err.Kind = llmtypes.KindRateLimit
			err.RetryAfter = upstream.ParseRetryAfter(res.Header.Get("Retry-After"))
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4<<10))
		return err
	}
	if out == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		return transportError("read Soniox response", err)
	}
	if len(raw) > maxResponseBytes || json.Unmarshal(raw, out) != nil {
		return providerError("invalid Soniox response")
	}
	return nil
}
