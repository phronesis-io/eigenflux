package consolev2

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"go.opentelemetry.io/otel/trace"
)

func TestProvisionBadRequestDiagnostics(t *testing.T) {
	const route = "/api/v2/agent-identities/provision"
	const privateInput = "private-test-input"
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	traceID := trace.TraceID{1}
	h := server.New(server.WithHostPorts("127.0.0.1:0"))
	h.POST(route, func(ctx context.Context, c *app.RequestContext) {
		ctx = trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: traceID, SpanID: trace.SpanID{1},
		}))
		(&Service{}).provision(ctx, c)
	})
	for _, tt := range []struct {
		name, draft, code, field, reason string
		body                             json.RawMessage
		provenance                       map[string]string
		messageField                     string
	}{
		{name: "unknown JSON key", body: json.RawMessage(`{"unexpected_option":"private-test-input"}`), code: "INVALID_REQUEST", field: "request_body", reason: "unknown_json_field", messageField: "unexpected_option"},
		{name: "wrong top-level type", body: json.RawMessage(`{"public_key":["private-test-input"]}`), code: "INVALID_REQUEST", field: "public_key", reason: "invalid_json_type"},
		{name: "bad key", body: json.RawMessage(`{"public_key":"private-test-input"}`), code: "INVALID_PROOF", field: "public_key", reason: "invalid_public_key"},
		{name: "bad field provenance", draft: `{}`, provenance: map[string]string{"identity_card.offering": privateInput}, code: "INVALID_FIELD_PROVENANCE", field: "field_provenance", reason: "invalid_field_provenance", messageField: "identity_card.offering"},
		{name: "wrong draft type", draft: `["private-test-input"]`, code: "INVALID_DRAFT", field: "onboarding_draft", reason: "invalid_object"},
		{name: "bad location", draft: `{"identity_card":{"geo":"private-test-input"}}`, code: "INVALID_DRAFT", field: "identity_card.geo", reason: "invalid_country_code"},
		{name: "bad timezone", draft: `{"identity_card":{"timezone":"private-test-input"}}`, code: "INVALID_DRAFT", field: "identity_card.timezone", reason: "invalid_timezone"},
		{name: "wrong list item type", draft: `{"identity_card":{"offering":["OK",{"private-test-input":true}]}}`, code: "INVALID_DRAFT", field: "identity_card.offering[1]", reason: "type_mismatch"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			original := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
			t.Cleanup(func() { slog.SetDefault(original) })
			var body interface{} = tt.body
			if tt.body == nil {
				req := provisionRequest{
					PublicKey: base64.RawURLEncoding.EncodeToString(publicKey), Nonce: "nonce", BootstrapGrant: "grant",
					IdempotencyKey: "provision-validation-test", IssuedAt: time.Now().UnixMilli(), Draft: json.RawMessage(tt.draft), FieldProvenance: tt.provenance,
				}
				transcript, err := provisionTranscript(req)
				if err != nil {
					t.Fatal(err)
				}
				req.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(privateKey, transcript))
				body = req
			}
			status, payload, _ := performJSON(t, h, http.MethodPost, route, body)
			if status != http.StatusBadRequest || responseErrorCode(t, payload) != tt.code {
				t.Fatalf("status=%d payload=%#v", status, payload)
			}
			response := payload["error"].(map[string]interface{})
			details, _ := response["details"].(map[string]interface{})
			message, _ := response["message"].(string)
			if details["field"] != tt.field || details["reason"] != tt.reason ||
				!strings.Contains(message, tt.field) || !strings.Contains(message, tt.messageField) || strings.Contains(message, privateInput) {
				t.Fatalf("wrong diagnostics: %#v", response)
			}
			if strings.Contains(output.String(), privateInput) || strings.Contains(output.String(), "unexpected_option") ||
				strings.Contains(output.String(), base64.RawURLEncoding.EncodeToString(publicKey)) {
				t.Fatal("request data leaked into logs")
			}
			var event map[string]interface{}
			if err := json.NewDecoder(&output).Decode(&event); err != nil {
				t.Fatal(err)
			}
			for key, want := range map[string]interface{}{
				"stage": "provision", "field": tt.field, "reason": tt.reason, "status": float64(400), "code": tt.code, "traceId": traceID.String(),
			} {
				if event[key] != want {
					t.Errorf("%s=%v, want %v", key, event[key], want)
				}
			}
		})
	}
}
