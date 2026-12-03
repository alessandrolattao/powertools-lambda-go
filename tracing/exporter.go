package tracing

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// defaultDaemonAddress is where a local X-Ray daemon or collector listens,
// used when AWS_XRAY_DAEMON_ADDRESS names no UDP address.
const defaultDaemonAddress = "127.0.0.1:2000"

// udpDatagramPrefix opens every datagram: the X-Ray daemon protocol header,
// then the prefix of OTLP traces in binary protobuf.
const udpDatagramPrefix = "{\"format\":\"json\",\"version\":1}\nT1S"

// udpClient is the otlptrace client that sends spans to the X-Ray endpoint
// Lambda runs next to the function: one datagram per export, the prefix and
// the base64 of the OTLP request, as the ADOT X-Ray UDP exporter writes them.
//
// It marshals TracesData, whose wire format is the one of the
// ExportTraceServiceRequest the endpoint decodes (field 1, the repeated
// ResourceSpans), so that the binary links the OTLP trace messages only,
// not the collector service with its gRPC stubs.
type udpClient struct {
	conn *net.UDPConn
}

// newUDPExporter returns the span exporter writing to the UDP address, in
// host:port form.
func newUDPExporter(ctx context.Context, address string) (*otlptrace.Exporter, error) {
	addr, err := net.ResolveUDPAddr("udp4", address)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", address, err)
	}
	conn, err := net.DialUDP("udp4", nil, addr)
	if err != nil {
		return nil, fmt.Errorf("dial %q: %w", address, err)
	}
	exporter, err := otlptrace.New(ctx, &udpClient{conn: conn})
	if err != nil {
		return nil, fmt.Errorf("start the exporter: %w", err)
	}
	return exporter, nil
}

// Start does nothing: the connection is open already.
func (c *udpClient) Start(context.Context) error {
	return nil
}

// Stop closes the connection.
func (c *udpClient) Stop(context.Context) error {
	if err := c.conn.Close(); err != nil {
		return fmt.Errorf("close the X-Ray UDP connection: %w", err)
	}
	return nil
}

// UploadTraces sends the spans in one datagram.
func (c *udpClient) UploadTraces(_ context.Context, spans []*tracepb.ResourceSpans) error {
	raw, err := proto.Marshal(&tracepb.TracesData{ResourceSpans: spans})
	if err != nil {
		return fmt.Errorf("marshal the spans: %w", err)
	}
	datagram := make([]byte, 0, len(udpDatagramPrefix)+base64.StdEncoding.EncodedLen(len(raw)))
	datagram = append(datagram, udpDatagramPrefix...)
	datagram = base64.StdEncoding.AppendEncode(datagram, raw)
	if _, err := c.conn.Write(datagram); err != nil {
		err = fmt.Errorf("send the spans to X-Ray: %w", err)
		otel.Handle(err)
		return err
	}
	return nil
}
