package mmmcp_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/obot-platform/mmmcp"
	"github.com/obot-platform/mmmcp/config"
	"github.com/obot-platform/mmmcp/testserver"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// propagatingTransport injects the request context's trace context, as an
// instrumented HTTP client would, and records the trace IDs it sends.
type propagatingTransport struct {
	mu       sync.Mutex
	traceIDs []trace.TraceID
}

func (p *propagatingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	otel.GetTextMapPropagator().Inject(req.Context(), propagation.HeaderCarrier(req.Header))
	if spanContext := trace.SpanContextFromContext(req.Context()); spanContext.IsValid() {
		p.mu.Lock()
		p.traceIDs = append(p.traceIDs, spanContext.TraceID())
		p.mu.Unlock()
	}
	return http.DefaultTransport.RoundTrip(req)
}

func (p *propagatingTransport) sent() []trace.TraceID {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]trace.TraceID(nil), p.traceIDs...)
}

func TestCompositeTracesFrontendAndComponentCalls(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previousProvider, previousPropagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		otel.SetTextMapPropagator(previousPropagator)
	})

	fixture := testserver.New(t, testserver.Options{
		Tools: []testserver.Tool{
			{
				Definition: &mcp.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}},
				Handler: func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
				},
			},
			{
				Definition: &mcp.Tool{Name: "fail", InputSchema: map[string]any{"type": "object"}},
				Handler: func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "boom"}}}, nil
				},
			},
		},
	})

	componentTransport := &propagatingTransport{}
	cfg := &config.Config{Servers: []config.Server{{Name: "example", Prefix: "demo", URL: fixture.URL}}}
	composite, err := mmmcp.New(t.Context(), cfg, mmmcp.Options{HTTPClient: &http.Client{Transport: componentTransport}})
	if err != nil {
		t.Fatal(err)
	}
	defer composite.Close()

	frontend := httptest.NewServer(composite.HTTPHandler())
	defer frontend.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:             frontend.URL,
		HTTPClient:           &http.Client{Transport: &propagatingTransport{}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	ctx, root := provider.Tracer("test").Start(t.Context(), "client")
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "demo__echo", Arguments: map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "demo__fail", Arguments: map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	root.End()

	rootID := root.SpanContext()
	frontendSpan := findSpan(t, recorder, "tools/call demo__echo", trace.SpanKindServer)
	if frontendSpan.Parent().SpanID() != rootID.SpanID() || frontendSpan.SpanContext().TraceID() != rootID.TraceID() {
		t.Fatalf("frontend span parent = %v, want client span %v", frontendSpan.Parent(), rootID)
	}
	assertAttribute(t, frontendSpan, "gen_ai.tool.name", "demo__echo")
	assertAttribute(t, frontendSpan, "mcp.method.name", "tools/call")

	componentSpan := findSpan(t, recorder, "tools/call echo", trace.SpanKindClient)
	if componentSpan.Parent().SpanID() != frontendSpan.SpanContext().SpanID() {
		t.Fatalf("component span parent = %v, want frontend span %v", componentSpan.Parent(), frontendSpan.SpanContext())
	}
	assertAttribute(t, componentSpan, "mmmcp.component.name", "example")

	failed := findSpan(t, recorder, "tools/call demo__fail", trace.SpanKindServer)
	if failed.Status().Code != codes.Error {
		t.Fatalf("failed tool span status = %v, want error", failed.Status())
	}
	assertAttribute(t, failed, "error.type", "tool_error")

	var propagated bool
	for _, traceID := range componentTransport.sent() {
		propagated = propagated || traceID == rootID.TraceID()
	}
	if !propagated {
		t.Fatalf("component requests carried trace IDs %v, want %v", componentTransport.sent(), rootID.TraceID())
	}
}

func findSpan(t *testing.T, recorder *tracetest.SpanRecorder, name string, kind trace.SpanKind) sdktrace.ReadOnlySpan {
	t.Helper()
	var names []string
	for _, span := range recorder.Ended() {
		if span.Name() == name && span.SpanKind() == kind {
			return span
		}
		names = append(names, span.Name()+"/"+span.SpanKind().String())
	}
	t.Fatalf("no %s span named %q; recorded %v", kind, name, names)
	return nil
}

func assertAttribute(t *testing.T, span sdktrace.ReadOnlySpan, key, want string) {
	t.Helper()
	for _, attr := range span.Attributes() {
		if attr.Key == attribute.Key(key) {
			if got := attr.Value.AsString(); got != want {
				t.Fatalf("%s %s = %q, want %q", span.Name(), key, got, want)
			}
			return
		}
	}
	t.Fatalf("%s has no %s attribute", span.Name(), key)
}
