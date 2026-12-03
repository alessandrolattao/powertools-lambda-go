package tracing

import (
	"bytes"
	"context"
	"encoding/base64"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

func sampleResourceSpans() []*tracepb.ResourceSpans {
	str := func(key, value string) *commonpb.KeyValue {
		return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
	}
	return []*tracepb.ResourceSpans{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{str("service.name", "payment"), str("cloud.provider", "aws")}},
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
				Attributes:        []*commonpb.KeyValue{str("faas.invocation_id", "req-1")},
				Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "declined"},
			}},
		}},
	}}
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
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, listener.Close()) })

	address, ok := listener.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)
	conn, err := net.DialUDP("udp4", nil, address)
	require.NoError(t, err)
	client := &udpClient{conn: conn}
	t.Cleanup(func() { assert.NoError(t, client.Stop(context.Background())) })

	spans := sampleResourceSpans()
	require.NoError(t, client.UploadTraces(context.Background(), spans))

	buf := make([]byte, 64*1024)
	require.NoError(t, listener.SetReadDeadline(time.Now().Add(5*time.Second)))
	n, _, err := listener.ReadFromUDP(buf)
	require.NoError(t, err)
	datagram := buf[:n]

	payload, ok := bytes.CutPrefix(datagram, []byte(udpDatagramPrefix))
	require.True(t, ok, "the datagram opens with the X-Ray header and the OTLP traces prefix")
	raw, err := base64.StdEncoding.DecodeString(string(payload))
	require.NoError(t, err)
	var request coltracepb.ExportTraceServiceRequest
	require.NoError(t, proto.Unmarshal(raw, &request))
	assert.True(t, proto.Equal(&coltracepb.ExportTraceServiceRequest{ResourceSpans: spans}, &request))
}

func TestNewUDPExporterRefusesAnAddressWithoutPort(t *testing.T) {
	t.Parallel()
	_, err := newUDPExporter(context.Background(), "not-an-address")
	require.Error(t, err)
}
