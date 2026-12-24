package colab

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type stubTokens struct {
	token string
}

func (s stubTokens) AccessToken(_ context.Context) (string, error) { return s.token, nil }

func TestStripXSSIPrefix(t *testing.T) {
	in := []byte(")]}'\n{\"ok\":true}")
	got := string(StripXSSIPrefix(in))
	if got != `{"ok":true}` {
		t.Fatalf("unexpected stripped body: %q", got)
	}
}

func TestUUIDToWebSafeBase64(t *testing.T) {
	got := UUIDToWebSafeBase64("12345678-1234-4123-8123-123456789abc")
	if len(got) != 44 {
		t.Fatalf("expected length 44, got %d (%q)", len(got), got)
	}
	if strings.Contains(got, "-") {
		t.Fatalf("expected dashes replaced with underscores: %q", got)
	}
	if !strings.HasSuffix(got, "........") {
		t.Fatalf("expected 8 dot padding chars: %q", got)
	}
}

func TestClientAssignListKeepAliveUnassign(t *testing.T) {
	var seenKeepAliveHeader string
	var seenAssignXSRF string
	var seenUnassignXSRF string
	var assignPhase int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("authuser") != "0" {
			http.Error(w, "missing authuser", http.StatusBadRequest)
			return
		}

		switch {
		case r.URL.Path == "/tun/m/assignments" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"m-s-abc","accelerator":"T4","variant":1,"machineShape":1,"runtimeProxyInfo":{"token":"ptok","tokenExpiresInSeconds":3600,"url":"https://8080-m-s-abc.prod.colab.dev"}}]}`))

		case r.URL.Path == "/tun/m/ccu-info" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":99.5,"consumptionRateHourly":1.96,"assignmentsCount":1}`))

		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
			assignPhase = 1
			if r.URL.Query().Get("accelerator") != "T4" || r.URL.Query().Get("shape") != "hm" {
				http.Error(w, "unexpected assign query: "+r.URL.RawQuery, http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(")]}'\n" + `{"acc":"T4","nbh":"abc","token":"xsrf-123","variant":"GPU"}`))

		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
			assignPhase = 2
			seenAssignXSRF = r.Header.Get(XSRFTokenHeader)
			_, _ = w.Write([]byte(")]}'\n" + `{"endpoint":"m-s-new","accelerator":"T4","variant":1,"runtimeProxyInfo":{"token":"new-ptok","tokenExpiresInSeconds":3600,"url":"https://8080-m-s-new.prod.colab.dev"}}`))

		case r.URL.Path == "/tun/m/m-s-new/keep-alive/" && r.Method == http.MethodGet:
			seenKeepAliveHeader = r.Header.Get(TunnelHeader)
			w.WriteHeader(http.StatusOK)

		case r.URL.Path == "/tun/m/unassign/m-s-new" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(")]}'\n" + `{"token":"unassign-xsrf"}`))

		case r.URL.Path == "/tun/m/unassign/m-s-new" && r.Method == http.MethodPost:
			seenUnassignXSRF = r.Header.Get(XSRFTokenHeader)
			w.WriteHeader(http.StatusOK)

		default:
			http.Error(w, "not found: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Client{
		Domain:     srv.URL,
		Tokens:     stubTokens{token: "test-token"},
		HTTPClient: srv.Client(),
	}
	ctx := context.Background()

	list, err := c.ListAssignments(ctx)
	if err != nil {
		t.Fatalf("ListAssignments: %v", err)
	}
	if len(list) != 1 || list[0].Endpoint != "m-s-abc" || list[0].ShapeLabel() != "High-RAM" {
		t.Fatalf("unexpected list: %+v", list)
	}

	ccu, err := c.GetCCUInfo(ctx)
	if err != nil || ccu.CurrentBalance != 99.5 {
		t.Fatalf("GetCCUInfo: %+v, err=%v", ccu, err)
	}

	assigned, err := c.Assign(ctx, AssignOptions{
		Variant:     VariantGPU,
		Accelerator: AccT4,
		HighRAM:     true,
	})
	if err != nil {
		t.Fatalf("Assign: %v", err)
	}
	if assignPhase != 2 || seenAssignXSRF != "xsrf-123" || assigned.Endpoint != "m-s-new" {
		t.Fatalf("unexpected assign result: phase=%d xsrf=%q assigned=%+v", assignPhase, seenAssignXSRF, assigned)
	}

	if err := c.KeepAlive(ctx, "m-s-new"); err != nil {
		t.Fatalf("KeepAlive: %v", err)
	}
	if seenKeepAliveHeader != TunnelHeaderValue {
		t.Fatalf("expected X-Colab-Tunnel=%q, got %q", TunnelHeaderValue, seenKeepAliveHeader)
	}

	if err := c.Unassign(ctx, "m-s-new"); err != nil {
		t.Fatalf("Unassign: %v", err)
	}
	if seenUnassignXSRF != "unassign-xsrf" {
		t.Fatalf("expected unassign xsrf token, got %q", seenUnassignXSRF)
	}
}

func TestAssignRecoversOrphanVMAfter503(t *testing.T) {
	listCalls := 0
	postCalls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tun/m/assignments" && r.Method == http.MethodGet:
			listCalls++
			if listCalls == 1 {
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
				return
			}
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"gpu-l4-orphan","accelerator":"L4","variant":1,"machineShape":0,"runtimeProxyInfo":{"token":"tok-l4","tokenExpiresInSeconds":3600,"url":"https://8080-l4.prod.colab.dev"}}]}`))

		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(")]}'\n" + `{"acc":"L4","nbh":"abc","token":"xsrf-l4","variant":"GPU"}`))

		case r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost:
			postCalls++
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`<!DOCTYPE html><title>Error 503 (Service Unavailable)!!1</title>`))

		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Client{
		Domain:     srv.URL,
		Tokens:     stubTokens{token: "test-token"},
		HTTPClient: srv.Client(),
	}

	got, err := c.Assign(context.Background(), AssignOptions{
		Variant:     VariantGPU,
		Accelerator: AccL4,
	})
	if err != nil {
		t.Fatalf("expected orphan VM recovery, got error: %v", err)
	}
	if got.Endpoint != "gpu-l4-orphan" || postCalls != 1 {
		t.Fatalf("unexpected recovery result: got=%+v postCalls=%d", got, postCalls)
	}
}
