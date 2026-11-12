package component

import (
	"context"
	"errors"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/obot-platform/mmmcp/config"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	// InstrumentationName names the OpenTelemetry tracer used by mmmcp.
	InstrumentationName = "github.com/obot-platform/mmmcp"

	// Attribute keys follow the OpenTelemetry MCP semantic conventions where they exist.
	AttrMCPMethodName   = attribute.Key("mcp.method.name")
	AttrMCPResourceURI  = attribute.Key("mcp.resource.uri")
	AttrMCPSessionID    = attribute.Key("mcp.session.id")
	AttrGenAIToolName   = attribute.Key("gen_ai.tool.name")
	AttrGenAIPromptName = attribute.Key("gen_ai.prompt.name")
	AttrGenAIOperation  = attribute.Key("gen_ai.operation.name")
	AttrErrorType       = attribute.Key("error.type")
	AttrRPCStatusCode   = attribute.Key("rpc.response.status_code")
	AttrComponentName   = attribute.Key("mmmcp.component.name")
)

// Tracer returns the tracer for mmmcp spans. It uses the global provider, which
// is a no-op unless the host process configures OpenTelemetry.
func Tracer() trace.Tracer {
	return otel.Tracer(InstrumentationName)
}

// OperationAttributes describes one MCP operation by method and the tool,
// prompt, or resource it targets.
func OperationAttributes(method, name, uri string) []attribute.KeyValue {
	attrs := []attribute.KeyValue{AttrMCPMethodName.String(method)}
	switch method {
	case "tools/call":
		attrs = append(attrs, AttrGenAIOperation.String("execute_tool"))
		if name != "" {
			attrs = append(attrs, AttrGenAIToolName.String(name))
		}
	case "prompts/get":
		if name != "" {
			attrs = append(attrs, AttrGenAIPromptName.String(name))
		}
	case "resources/read", "resources/subscribe", "resources/unsubscribe":
		if uri != "" {
			attrs = append(attrs, AttrMCPResourceURI.String(uri))
		}
	}
	return attrs
}

// SpanName returns the span name the MCP semantic conventions recommend:
// the method followed by the tool or prompt name when there is one.
func SpanName(method, name string) string {
	if name != "" && (method == "tools/call" || method == "prompts/get") {
		return method + " " + name
	}
	return method
}

// StartComponentSpan starts a client span for one call to a downstream component.
func StartComponentSpan(ctx context.Context, server config.Server, method, name, uri string) (context.Context, trace.Span) {
	attrs := append(OperationAttributes(method, name, uri), AttrComponentName.String(server.Name))
	return Tracer().Start(ctx, SpanName(method, name),
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...),
	)
}

// EndSpan records the outcome of an MCP operation and ends its span. A tool
// result with isError set is a failed operation of type "tool_error".
func EndSpan(span trace.Span, result mcp.Result, err error) {
	RecordOutcome(span, result, err)
	span.End()
}

// RecordOutcome records the error, if any, of an MCP operation on its span.
func RecordOutcome(span trace.Span, result mcp.Result, err error) {
	if err != nil {
		errorType := "_OTHER"
		if rpcErr, ok := errors.AsType[*jsonrpc.Error](err); ok {
			errorType = strconv.FormatInt(rpcErr.Code, 10)
			span.SetAttributes(AttrRPCStatusCode.String(errorType))
		}
		span.SetAttributes(AttrErrorType.String(errorType))
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return
	}
	if toolResult, ok := result.(*mcp.CallToolResult); ok && toolResult != nil && toolResult.IsError {
		span.SetAttributes(AttrErrorType.String("tool_error"))
		span.SetStatus(codes.Error, "tool returned an error result")
	}
}
