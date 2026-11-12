package mmmcp

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/obot-platform/mmmcp/component"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// tracingMiddleware starts a server span for each frontend MCP operation.
//
// The SDK runs method handlers on the session's context rather than the HTTP
// request's, so the parent span is taken from the trace context headers of the
// HTTP request that carried the message. Component calls made while handling
// the operation are recorded as its children.
func tracingMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			var sessionID string
			if extra := request.GetExtra(); extra != nil && extra.Header != nil {
				ctx = otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(extra.Header))
			}
			if session := request.GetSession(); session != nil {
				sessionID = session.ID()
			}

			name, uri := operationTarget(request)
			attrs := component.OperationAttributes(method, name, uri)
			if sessionID != "" {
				attrs = append(attrs, component.AttrMCPSessionID.String(sessionID))
			}
			ctx, span := component.Tracer().Start(ctx, component.SpanName(method, name),
				trace.WithSpanKind(trace.SpanKindServer),
				trace.WithAttributes(attrs...),
			)
			result, err := next(ctx, method, request)
			component.EndSpan(span, result, err)
			return result, err
		}
	}
}

// operationTarget returns the tool or prompt name, or the resource URI, that a request targets.
func operationTarget(request mcp.Request) (name, uri string) {
	switch request := request.(type) {
	case *mcp.CallToolRequest:
		if request.Params != nil {
			return request.Params.Name, ""
		}
	case *mcp.GetPromptRequest:
		if request.Params != nil {
			return request.Params.Name, ""
		}
	case *mcp.ReadResourceRequest:
		if request.Params != nil {
			return "", request.Params.URI
		}
	case *mcp.SubscribeRequest:
		if request.Params != nil {
			return "", request.Params.URI
		}
	case *mcp.UnsubscribeRequest:
		if request.Params != nil {
			return "", request.Params.URI
		}
	}
	return "", ""
}
