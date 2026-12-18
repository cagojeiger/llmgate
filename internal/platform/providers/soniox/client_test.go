package soniox

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"llmgate/internal/domain/llmtypes"
)

const (
	fixtureFile   = "84c32fc6-4fb5-4e7a-b656-b5ec70493753"
	fixtureJob    = "73d4357d-cad2-4338-a60d-ec6f2044f721"
	fixtureTokens = `[{"text":"안녕","start_ms":0,"end_ms":300,"confidence":0.95}]`
)

func TestTranscribePollsAndCleansUp(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status string
	}{
		{"completed", "completed"},
		{"failed job", "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			var callsMu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := r.Method + " " + r.URL.Path
				callsMu.Lock()
				calls = append(calls, call)
				callsMu.Unlock()
				if r.Header.Get("Authorization") != "Bearer provider-key" {
					t.Error("missing Soniox auth")
				}
				switch call {
				case "POST /v1/files":
					f, h, err := r.FormFile("file")
					if err != nil {
						t.Error(err)
						w.WriteHeader(400)
						return
					}
					defer f.Close()
					body, err := io.ReadAll(f)
					if err != nil || string(body) != "original PCM" || h.Filename != "sample.wav" {
						t.Errorf("upload changed: %q, %q, %v", body, h.Filename, err)
					}
					w.WriteHeader(201)
					_, _ = io.WriteString(w, `{"id":"`+fixtureFile+`"}`)
				case "POST /v1/transcriptions":
					var job map[string]any
					if err := json.NewDecoder(r.Body).Decode(&job); err != nil {
						t.Error(err)
					}
					want := map[string]any{"model": "stt-async-v6", "file_id": fixtureFile, "language_hints": []any{"ko"}, "context": "prompt"}
					if !reflect.DeepEqual(job, want) {
						t.Errorf("job = %+v", job)
					}
					w.WriteHeader(201)
					_, _ = io.WriteString(w, `{"id":"`+fixtureJob+`","status":"queued"}`)
				case "GET /v1/transcriptions/" + fixtureJob:
					_, _ = io.WriteString(w, `{"id":"`+fixtureJob+`","status":"`+tc.status+`","audio_duration_ms":1250}`)
				case "GET /v1/transcriptions/" + fixtureJob + "/transcript":
					_, _ = io.WriteString(w, `{"text":"안녕","tokens":`+fixtureTokens+`}`)
				case "DELETE /v1/transcriptions/" + fixtureJob, "DELETE /v1/files/" + fixtureFile:
					w.WriteHeader(204)
				default:
					t.Errorf("unexpected call %s", call)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			client := New(server.URL+"/v1", "provider-key")
			client.pollInterval = time.Millisecond
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			out, err := client.Transcribe(ctx, &llmtypes.TranscriptionRequest{Model: "stt-async-v6", Audio: []byte("original PCM"), Filename: "sample.wav", Language: "ko", Prompt: "prompt"})
			want := []string{"POST /v1/files", "POST /v1/transcriptions", "GET /v1/transcriptions/" + fixtureJob}
			if tc.status == "completed" {
				want = append(want, "GET /v1/transcriptions/"+fixtureJob+"/transcript")
				if err != nil || out.Text != "안녕" || out.Duration != 1.25 || string(out.SonioxTokens) != fixtureTokens {
					t.Fatalf("result=%+v error=%v", out, err)
				}
			} else if llmtypes.ErrorKindOf(err) != llmtypes.KindUpstream {
				t.Fatalf("expected a provider failure, got %v", err)
			}
			want = append(want, "DELETE /v1/transcriptions/"+fixtureJob, "DELETE /v1/files/"+fixtureFile)
			callsMu.Lock()
			defer callsMu.Unlock()
			if !reflect.DeepEqual(calls, want) {
				t.Errorf("calls = %v, want %v", calls, want)
			}
		})
	}
}

func TestTranscribeCanceledJobCleanupKeepsProcessingAudio(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/files":
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"id":"`+fixtureFile+`"}`)
		case "POST /v1/transcriptions":
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"id":"`+fixtureJob+`","status":"processing"}`)
		case "GET /v1/transcriptions/" + fixtureJob:
			cancel()
		case "DELETE /v1/transcriptions/" + fixtureJob:
			w.WriteHeader(409)
		default:
			t.Errorf("unexpected request after cancellation: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client := New(server.URL+"/v1", "provider-key")
	client.pollInterval = time.Millisecond
	_, err := client.Transcribe(ctx, &llmtypes.TranscriptionRequest{Model: "stt-async-v6", Audio: []byte("original PCM")})
	if llmtypes.ErrorKindOf(err) != llmtypes.KindClientClosed {
		t.Errorf("expected canceled provider request, got %v", err)
	}
}
