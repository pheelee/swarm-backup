package manager

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/docker/docker/api/types/swarm"
)

func TestQuiesceHTTPAcquireRenewAndRelease(t *testing.T) {
	client := newFakeQuiesceClient(replicatedQuiesceService(3))
	quiescer := newTestQuiescer(t, client, 100*time.Millisecond)
	handler, err := NewHandlerWithQuiescer("token", quiescer)
	if err != nil {
		t.Fatal(err)
	}
	request := validQuiesceRequest()
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	response := apiRequest(handler, http.MethodPost, "/v1/quiesce", "token", body)
	if response.Code != http.StatusOK {
		t.Fatalf("quiesce status = %d, body=%s", response.Code, response.Body.String())
	}
	var acquired struct {
		Lease      string   `json:"lease"`
		TTLSeconds int      `json:"ttl_seconds"`
		Services   []string `json:"services"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &acquired); err != nil {
		t.Fatal(err)
	}
	if acquired.Lease == "" || acquired.TTLSeconds <= 0 ||
		len(acquired.Services) != 1 || acquired.Services[0] != "service-id" {
		t.Fatalf("quiesce response = %+v", acquired)
	}
	renewBody := []byte(`{"lease":"` + acquired.Lease + `"}`)
	response = apiRequest(handler, http.MethodPost, "/v1/renew", "token", renewBody)
	if response.Code != http.StatusOK {
		t.Fatalf("renew status = %d, body=%s", response.Code, response.Body.String())
	}
	releaseBody := []byte(`{"lease":"` + acquired.Lease + `","result":"ok"}`)
	response = apiRequest(handler, http.MethodPost, "/v1/release", "token", releaseBody)
	if response.Code != http.StatusOK {
		t.Fatalf("release status = %d, body=%s", response.Code, response.Body.String())
	}
	if got := *client.services["service-id"].Spec.Mode.Replicated.Replicas; got != 3 {
		t.Fatalf("released replicas = %d, want 3", got)
	}
}

func TestQuiescePreviewDoesNotMutateAndLeaseCanBeInspected(t *testing.T) {
	client := newFakeQuiesceClient(replicatedQuiesceService(3))
	quiescer := newTestQuiescer(t, client, time.Second)
	handler, err := NewHandlerWithQuiescer("token", quiescer)
	if err != nil {
		t.Fatal(err)
	}
	request := validQuiesceRequest()
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	response := apiRequest(handler, http.MethodPost, "/v1/quiesce/preview", "token", body)
	if response.Code != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", response.Code, response.Body.String())
	}
	var preview QuiescePreview
	if err := json.Unmarshal(response.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.Target != request.Target || preview.NodeID != request.NodeID || len(preview.Services) != 1 || preview.Services[0].Action != "scale replicated service from 3 replicas to 0" {
		t.Fatalf("preview=%+v", preview)
	}
	service := client.services["service-id"]
	if got := *service.Spec.Mode.Replicated.Replicas; got != 3 || hasQuiesceRecord(service.Spec.Labels) || client.updates != 0 {
		t.Fatalf("preview mutated service: replicas=%d labels=%v updates=%d", got, service.Spec.Labels, client.updates)
	}
	lease, err := quiescer.Quiesce(t.Context(), request)
	if err != nil {
		t.Fatalf("preview reserved the target: %v", err)
	}
	response = apiRequest(handler, http.MethodPost, "/v1/lease", "token", []byte(`{"lease":"`+lease.ID+`"}`))
	if response.Code != http.StatusOK {
		t.Fatalf("inspect status=%d body=%s", response.Code, response.Body.String())
	}
	var inspected map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &inspected); err != nil {
		t.Fatal(err)
	}
	if inspected["target"] != request.Target || inspected["purpose"] != request.Purpose {
		t.Fatalf("inspected lease=%+v", inspected)
	}
	if err := quiescer.Release(t.Context(), lease.ID, "ok"); err != nil {
		t.Fatal(err)
	}
}

func TestQuiesceHTTPRejectsInvalidAndOwnedRequests(t *testing.T) {
	service := replicatedQuiesceService(1)
	service.Spec.TaskTemplate.ContainerSpec.Labels = map[string]string{
		swarmBackupComponentLabel: "agent",
	}
	client := newFakeQuiesceClient(service)
	handler, err := NewHandlerWithQuiescer("token", newTestQuiescer(t, client, 1))
	if err != nil {
		t.Fatal(err)
	}
	invalid := []byte(`{"target":"volume:db","node_id":"node-1","purpose":"backup","consistency":"live","request_id":"r1"}`)
	response := apiRequest(handler, http.MethodPost, "/v1/quiesce", "token", invalid)
	if response.Code != http.StatusForbidden {
		t.Fatalf("invalid consistency status = %d, want 403", response.Code)
	}
	response = apiRequest(handler, http.MethodPost, "/v1/quiesce", "token",
		[]byte(`{"target":"volume:db","node_id":"node-1","purpose":"backup","consistency":"stop","request_id":"r1"}`))
	if response.Code != http.StatusForbidden {
		t.Fatalf("owned service status = %d, want 403", response.Code)
	}
	response = apiRequest(handler, http.MethodPost, "/v1/quiesce", "token",
		[]byte(`{"target":"","node_id":"node-1","purpose":"backup","consistency":"stop","request_id":"r2"}`))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid request status = %d, want 400", response.Code)
	}
}

func TestQuiesceHTTPUnknownEndpointAndMethod(t *testing.T) {
	service := swarm.Service{
		ID:   "other",
		Spec: swarm.ServiceSpec{TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{}}},
	}
	handler, err := NewHandlerWithQuiescer("token",
		newTestQuiescer(t, newFakeQuiesceClient(service), 1))
	if err != nil {
		t.Fatal(err)
	}
	response := apiRequest(handler, http.MethodGet, "/v1/quiesce", "token", nil)
	if response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET quiesce status = %d, want 405", response.Code)
	}
	response = apiRequest(handler, http.MethodPost, "/v1/unknown", "token", []byte(`{}`))
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown endpoint status = %d, want 404", response.Code)
	}
}

func apiRequest(handler http.Handler, method, path, token string, body []byte) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
