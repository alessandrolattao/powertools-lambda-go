package tracing

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

func stringKV(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
}

func sampleResourceSpans() []*tracepb.ResourceSpans {
	return []*tracepb.ResourceSpans{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{stringKV("service.name", "payment"), stringKV("cloud.provider", "aws")}},
		ScopeSpans: []*tracepb.ScopeSpans{{
			Scope: &commonpb.InstrumentationScope{Name: instrumentation},
			Spans: []*tracepb.Span{{
				TraceId:           bytes.Repeat([]byte{1}, 16),
				SpanId:            bytes.Repeat([]byte{2}, 8),
				ParentSpanId:      bytes.Repeat([]byte{3}, 8),
				Name:              "handle",
				Kind:              tracepb.Span_SPAN_KIND_SERVER,
				StartTimeUnixNano: 1,
				EndTimeUnixNano:   2,
				Attributes:        []*commonpb.KeyValue{stringKV("faas.invocation_id", "req-1")},
				Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "declined"},
			}},
		}},
	}}
}

// sampleSpan is the one span of request.
func sampleSpan(request []*tracepb.ResourceSpans) *tracepb.Span {
	return request[0].GetScopeSpans()[0].GetSpans()[0]
}

// closeAtCleanup calls closer when the test ends, and lets it find what it
// closes closed already by the test.
func closeAtCleanup(t *testing.T, closer func() error) {
	t.Helper()
	t.Cleanup(func() {
		if err := closer(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Error(err)
		}
	})
}

// udpEndpoint listens on a loopback UDP port and returns the client of the
// exporter dialed to it.
func udpEndpoint(t *testing.T) (*net.UDPConn, *udpClient) {
	t.Helper()
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	closeAtCleanup(t, listener.Close)

	address, ok := listener.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)
	conn, err := net.DialUDP("udp4", nil, address)
	require.NoError(t, err)
	client := &udpClient{conn: conn}
	closeAtCleanup(t, func() error { return client.Stop(context.Background()) })
	return listener, client
}

// receiveDatagram reads the next datagram the listener gets.
func receiveDatagram(t *testing.T, listener *net.UDPConn) []byte {
	t.Helper()
	buf := make([]byte, 64*1024)
	require.NoError(t, listener.SetReadDeadline(time.Now().Add(5*time.Second)))
	n, _, err := listener.ReadFromUDP(buf)
	require.NoError(t, err)
	return buf[:n]
}

// decodeRequest decodes a datagram of the exporter.
func decodeRequest(t *testing.T, datagram []byte) *coltracepb.ExportTraceServiceRequest {
	t.Helper()
	payload, ok := bytes.CutPrefix(datagram, []byte(udpDatagramPrefix))
	require.True(t, ok, "the datagram opens with the X-Ray header and the OTLP traces prefix")
	raw, err := base64.StdEncoding.DecodeString(string(payload))
	require.NoError(t, err)
	var request coltracepb.ExportTraceServiceRequest
	require.NoError(t, proto.Unmarshal(raw, &request))
	return &request
}

// exporterReports collects what the exporter hands the OpenTelemetry error
// handler, for the test's duration.
type exporterReports struct {
	mu   sync.Mutex
	errs []error
}

func captureExporterReports(t *testing.T) *exporterReports {
	t.Helper()
	reports := &exporterReports{}
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		reports.mu.Lock()
		defer reports.mu.Unlock()
		reports.errs = append(reports.errs, err)
	}))
	t.Cleanup(func() { otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) {})) })
	return reports
}

// matching returns the reports that wrap target.
func (r *exporterReports) matching(target error) []error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found []error
	for _, err := range r.errs {
		if errors.Is(err, target) {
			found = append(found, err)
		}
	}
	return found
}

func TestTracesDataHasTheWireFormatOfTheExportRequest(t *testing.T) {
	t.Parallel()
	spans := sampleResourceSpans()
	deterministic := proto.MarshalOptions{Deterministic: true}

	ours, err := deterministic.Marshal(&tracepb.TracesData{ResourceSpans: spans})
	require.NoError(t, err)
	theirs, err := deterministic.Marshal(&coltracepb.ExportTraceServiceRequest{ResourceSpans: spans})
	require.NoError(t, err)

	assert.Equal(t, theirs, ours, "the X-Ray endpoint decodes an ExportTraceServiceRequest")
}

func TestUDPExporterWritesOneDatagramPerExport(t *testing.T) {
	t.Parallel()
	listener, client := udpEndpoint(t)

	spans := sampleResourceSpans()
	require.NoError(t, client.UploadTraces(context.Background(), spans))

	request := decodeRequest(t, receiveDatagram(t, listener))
	assert.True(t, proto.Equal(&coltracepb.ExportTraceServiceRequest{ResourceSpans: spans}, request))
}

func TestNewUDPExporterRefusesAnAddressWithoutPort(t *testing.T) {
	t.Parallel()
	_, err := newUDPExporter(context.Background(), "not-an-address")
	require.Error(t, err)
}

// A span whose datagram is over the limit loses its largest pieces, the
// annotations last, and still reaches X-Ray; the first such span of an
// instrumentation scope is reported, once.
func TestUDPExporterCutsASpanThatDoesNotFitOneDatagram(t *testing.T) { //nolint:paralleltest // it replaces the OpenTelemetry error handler
	reports := captureExporterReports(t)
	listener, client := udpEndpoint(t)

	oversized := func() []*tracepb.ResourceSpans {
		request := sampleResourceSpans()
		span := sampleSpan(request)
		span.Attributes = append(span.Attributes,
			stringKV("order_id", "o-1"),
			&commonpb.KeyValue{Key: AnnotationsAttribute, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{
				ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.AnyValue{{Value: &commonpb.AnyValue_StringValue{StringValue: "order_id"}}}},
			}}},
			stringKV(MetadataAttributePrefix+"payment", `{"order":"`+strings.Repeat("m", 30<<10)+`"}`),
		)
		span.Events = []*tracepb.Span_Event{{
			Name:       "exception",
			Attributes: []*commonpb.KeyValue{stringKV("exception.message", strings.Repeat("e", 60<<10))},
		}}
		span.Status.Message = strings.Repeat("s", 4<<10)
		return request
	}

	for range 2 {
		require.NoError(t, client.UploadTraces(context.Background(), oversized()))

		datagram := receiveDatagram(t, listener)
		assert.LessOrEqual(t, len(datagram), maxDatagram)
		span := sampleSpan(decodeRequest(t, datagram).GetResourceSpans())
		assert.Equal(t, "handle", span.GetName())
		assert.Empty(t, span.GetEvents(), "the largest piece, the exception event, is dropped")
		assert.EqualValues(t, 1, span.GetDroppedEventsCount())
		assert.Zero(t, span.GetDroppedAttributesCount(), "the rest fits")
		keys := make([]string, 0, len(span.GetAttributes()))
		for _, kv := range span.GetAttributes() {
			keys = append(keys, kv.GetKey())
		}
		assert.ElementsMatch(t, []string{"faas.invocation_id", "order_id", AnnotationsAttribute, MetadataAttributePrefix + "payment"}, keys)
		assert.Len(t, span.GetStatus().GetMessage(), 4<<10)
		assert.Equal(t, tracepb.Status_STATUS_CODE_ERROR, span.GetStatus().GetCode())
	}

	cut := reports.matching(errSpanCut)
	require.Len(t, cut, 1, "one report for the scope, not one per span")
	assert.Contains(t, cut[0].Error(), `"handle"`)
	assert.Contains(t, cut[0].Error(), "event exception")
}

// The largest pieces go first, and annotations, which X-Ray indexes, last.
func TestUDPExporterKeepsTheAnnotationsToTheLast(t *testing.T) {
	t.Parallel()
	listener, client := udpEndpoint(t)

	request := sampleResourceSpans()
	span := sampleSpan(request)
	span.Attributes = append(span.Attributes,
		stringKV("order_id", strings.Repeat("a", 30<<10)),
		&commonpb.KeyValue{Key: AnnotationsAttribute, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{
			ArrayValue: &commonpb.ArrayValue{Values: []*commonpb.AnyValue{{Value: &commonpb.AnyValue_StringValue{StringValue: "order_id"}}}},
		}}},
		stringKV("small", "kept"),
		stringKV("payload", strings.Repeat("p", 15<<10)),
		stringKV("query", strings.Repeat("q", 10<<10)),
	)
	require.NoError(t, client.UploadTraces(context.Background(), request))

	got := sampleSpan(decodeRequest(t, receiveDatagram(t, listener)).GetResourceSpans())
	attrs := map[string]*commonpb.AnyValue{}
	for _, kv := range got.GetAttributes() {
		attrs[kv.GetKey()] = kv.GetValue()
	}
	assert.Len(t, attrs["order_id"].GetStringValue(), 30<<10, "the annotation, the largest attribute, is kept")
	assert.Contains(t, attrs, AnnotationsAttribute)
	assert.NotContains(t, attrs, "payload", "the largest of the other attributes is dropped")
	assert.Len(t, attrs["query"].GetStringValue(), 10<<10, "and that is enough")
	assert.Equal(t, "kept", attrs["small"].GetStringValue())
	assert.EqualValues(t, 1, got.GetDroppedAttributesCount())
}

// A span that cannot fit even stripped (here, its name) is not sent; it is
// reported once, and the exporter goes on with the next spans.
func TestUDPExporterReportsASpanTooLargeToSendOnce(t *testing.T) { //nolint:paralleltest // it replaces the OpenTelemetry error handler
	reports := captureExporterReports(t)
	listener, client := udpEndpoint(t)

	for range 3 {
		request := sampleResourceSpans()
		sampleSpan(request).Name = strings.Repeat("n", 64<<10)
		require.NoError(t, client.UploadTraces(context.Background(), request),
			"the exporter handles the span itself, so the SDK does not report it again")
	}
	require.NoError(t, client.UploadTraces(context.Background(), sampleResourceSpans()))

	assert.Equal(t, "handle", sampleSpan(decodeRequest(t, receiveDatagram(t, listener)).GetResourceSpans()).GetName(),
		"the datagram that arrives is the next span's")
	tooLarge := reports.matching(errSpanTooLarge)
	require.Len(t, tooLarge, 1)
	assert.Contains(t, tooLarge[0].Error(), instrumentation)
	assert.Less(t, len(tooLarge[0].Error()), 1<<10, "the report shortens the name that is too large")
}

// A write that fails is returned, for the SDK to report, and not handed to
// the error handler as well: one report per failure.
func TestUDPExporterReportsAFailedWriteOnce(t *testing.T) { //nolint:paralleltest // it replaces the OpenTelemetry error handler
	reports := captureExporterReports(t)
	_, client := udpEndpoint(t)
	require.NoError(t, client.conn.Close())

	err := client.UploadTraces(context.Background(), sampleResourceSpans())
	require.ErrorIs(t, err, net.ErrClosed)
	assert.Empty(t, reports.matching(net.ErrClosed))
}
