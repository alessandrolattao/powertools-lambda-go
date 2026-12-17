package tracing

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/alessandrolattao/powertools-lambda-go/internal/debug"
)

// defaultDaemonAddress is where a local X-Ray daemon or collector listens,
// used when AWS_XRAY_DAEMON_ADDRESS names no UDP address.
const defaultDaemonAddress = "127.0.0.1:2000"

// udpDatagramPrefix opens every datagram: the X-Ray daemon protocol header,
// then the prefix of OTLP traces in binary protobuf.
const udpDatagramPrefix = "{\"format\":\"json\",\"version\":1}\nT1S"

// maxDatagram is the largest datagram the exporter writes: the payload of an
// IPv4 UDP datagram, 65,535 bytes less the IP and UDP headers. Linux refuses
// a larger write with EMSGSIZE, "message too long", and the span is lost.
// Since the datagram carries the span in base64, the span itself gets about
// 48 KiB of it.
const maxDatagram = 65535 - 20 - 8

// refusalsReported is the length of a run of refused datagrams that is
// reported. A single refusal is transient (see udpClient.write).
const refusalsReported = 2

// Problems the exporter handles itself, and reports through the
// OpenTelemetry error handler (see udpClient.report).
var (
	// errSpanCut reports spans sent without some of their attributes, events
	// or status message, so as to fit one datagram.
	errSpanCut = errors.New("tracing: span cut to fit the X-Ray UDP datagram")
	// errSpanTooLarge reports spans that do not fit one datagram even
	// stripped, and are not sent.
	errSpanTooLarge = errors.New("tracing: span too large for the X-Ray UDP datagram, not sent")
	// errRefused reports a run of datagrams the X-Ray endpoint refused.
	errRefused = errors.New("tracing: the X-Ray endpoint keeps refusing the spans")
)

// udpClient is the otlptrace client that sends spans to the X-Ray endpoint
// Lambda runs next to the function: one datagram per export, the prefix and
// the base64 of the OTLP request, as the ADOT X-Ray UDP exporter writes them.
//
// It marshals TracesData, whose wire format is the one of the
// ExportTraceServiceRequest the endpoint decodes (field 1, the repeated
// ResourceSpans), so that the binary links the OTLP trace messages only,
// not the collector service with its gRPC stubs.
//
// What goes wrong is reported once. UploadTraces returns the error of a write
// that failed, which the span processor hands to the OpenTelemetry error
// handler, and nothing else does. A span cut to fit a datagram, a span too
// large to send and a run of refused datagrams are handled by the client
// itself: it reports each cause the first time only, and every occurrence to
// the debug log (POWERTOOLS_DEBUG), so that a function that keeps producing
// such spans does not write one warning per span for as long as it runs.
type udpClient struct {
	conn *net.UDPConn

	mu sync.Mutex
	// refused counts the exports in a row whose write met a refusal.
	refused int
	// reported holds the causes already handed to the error handler.
	reported map[string]bool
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

// UploadTraces sends the spans in one datagram, cut to fit it if they are
// larger (see fit).
func (c *udpClient) UploadTraces(ctx context.Context, spans []*tracepb.ResourceSpans) error {
	size := datagramSize(spans)
	if size > maxDatagram && !c.fit(ctx, spans, size) {
		return nil
	}
	raw, err := proto.Marshal(&tracepb.TracesData{ResourceSpans: spans})
	if err != nil {
		return fmt.Errorf("marshal the spans: %w", err)
	}
	datagram := make([]byte, 0, len(udpDatagramPrefix)+base64.StdEncoding.EncodedLen(len(raw)))
	datagram = append(datagram, udpDatagramPrefix...)
	datagram = base64.StdEncoding.AppendEncode(datagram, raw)
	return c.write(ctx, datagram)
}

// datagramSize returns the size of the datagram that carries spans.
func datagramSize(spans []*tracepb.ResourceSpans) int {
	return len(udpDatagramPrefix) + base64.StdEncoding.EncodedLen(proto.Size(&tracepb.TracesData{ResourceSpans: spans}))
}

// piece is a part of a span that fit can drop.
type piece struct {
	what string // "attribute db.query.text", "event exception", ...
	size int
	// annotation marks an annotation, or their list, which X-Ray indexes.
	annotation bool
	drop       func()
}

// fit cuts spans down to one datagram, and reports whether they fit.
//
// The span processor New configures exports one span at a time, and the
// OpenTelemetry span limits (see spanLimits) keep attribute values short
// enough for a span to fit. What they do not bound can still take a span
// past the datagram: event attributes, which the Go SDK does not truncate
// (the message of a recorded error, a stack trace), the status message,
// many long attributes. X-Ray takes a segment document "up to 64 kB", and
// metadata "can be any size, as long as the segment document doesn't exceed
// the maximum size"; udp(7) asks an application whose datagram is too large
// to "decrease the packet size". So fit drops the largest pieces of the
// spans first, attributes (X-Ray metadata included), events, links and the
// status message, then, only if that is not enough, the annotations, which
// X-Ray indexes. A span keeps its ids, name, kind, times and status code,
// so the trace stays whole, and counts what it lost in the OTLP
// dropped_attributes_count, dropped_events_count and dropped_links_count
// fields.
//
// A span that does not fit even then (a name, or a resource, larger than a
// datagram) is not sent. Either outcome is reported once per instrumentation
// scope.
func (c *udpClient) fit(ctx context.Context, spans []*tracepb.ResourceSpans, size int) bool {
	pieces := spanPieces(spans)
	slices.SortStableFunc(pieces, func(a, b piece) int {
		if a.annotation != b.annotation {
			if a.annotation {
				return 1
			}
			return -1
		}
		return cmp.Compare(b.size, a.size)
	})

	var dropped []string
	fitted := datagramSize(spans)
	for _, p := range pieces {
		if fitted <= maxDatagram {
			break
		}
		p.drop()
		dropped = append(dropped, p.what)
		fitted = datagramSize(spans)
	}

	span, scope := describeSpans(spans)
	if fitted > maxDatagram {
		c.report(ctx, "too large "+scope, fmt.Errorf("%w: span %q of %s encodes to a %d-byte datagram, %d bytes without its attributes and events, over the %d bytes of a UDP datagram",
			errSpanTooLarge, span, scope, size, fitted, maxDatagram))
		return false
	}
	c.report(ctx, "cut "+scope, fmt.Errorf("%w: span %q of %s encodes to a %d-byte datagram, over the %d bytes of a UDP datagram: sent without %s",
		errSpanCut, span, scope, size, maxDatagram, summarize(dropped)))
	return true
}

// spanPieces lists what fit may drop from spans.
func spanPieces(spans []*tracepb.ResourceSpans) []piece {
	var pieces []piece
	for _, rs := range spans {
		for _, ss := range rs.GetScopeSpans() {
			for _, span := range ss.GetSpans() {
				pieces = append(pieces, droppable(span)...)
			}
		}
	}
	return pieces
}

// droppable lists the pieces of one span.
func droppable(span *tracepb.Span) []piece {
	annotations := map[string]bool{AnnotationsAttribute: true}
	for _, kv := range span.GetAttributes() {
		if kv.GetKey() == AnnotationsAttribute {
			for _, v := range kv.GetValue().GetArrayValue().GetValues() {
				annotations[v.GetStringValue()] = true
			}
		}
	}

	var pieces []piece
	for _, kv := range span.GetAttributes() {
		pieces = append(pieces, piece{
			what:       "attribute " + kv.GetKey(),
			size:       proto.Size(kv),
			annotation: annotations[kv.GetKey()],
			drop: func() {
				span.Attributes = slices.DeleteFunc(span.GetAttributes(), func(x *commonpb.KeyValue) bool { return x == kv })
				span.DroppedAttributesCount++
			},
		})
	}
	for _, event := range span.GetEvents() {
		pieces = append(pieces, piece{
			what: "event " + event.GetName(),
			size: proto.Size(event),
			drop: func() {
				span.Events = slices.DeleteFunc(span.GetEvents(), func(x *tracepb.Span_Event) bool { return x == event })
				span.DroppedEventsCount++
			},
		})
	}
	for _, link := range span.GetLinks() {
		pieces = append(pieces, piece{
			what: "a link",
			size: proto.Size(link),
			drop: func() {
				span.Links = slices.DeleteFunc(span.GetLinks(), func(x *tracepb.Span_Link) bool { return x == link })
				span.DroppedLinksCount++
			},
		})
	}
	if status := span.GetStatus(); status.GetMessage() != "" {
		pieces = append(pieces, piece{
			what: "the status message",
			size: len(status.GetMessage()),
			drop: func() { status.Message = "" },
		})
	}
	return pieces
}

// describeSpans names the first span of spans and its instrumentation scope,
// each shortened for a report: the name may be what is too large.
func describeSpans(spans []*tracepb.ResourceSpans) (span, scope string) {
	for _, rs := range spans {
		for _, ss := range rs.GetScopeSpans() {
			for _, s := range ss.GetSpans() {
				return shorten(s.GetName()), shorten(cmp.Or(ss.GetScope().GetName(), "an unnamed instrumentation scope"))
			}
		}
	}
	return "", "no instrumentation scope"
}

// shorten cuts s to at most 128 bytes, on a character boundary.
func shorten(s string) string {
	const most = 128
	if len(s) <= most {
		return s
	}
	cut := most
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// summarize lists what fit dropped, the first ones by name.
func summarize(dropped []string) string {
	const named = 8
	if len(dropped) <= named {
		return strings.Join(dropped, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(dropped[:named], ", "), len(dropped)-named)
}

// write sends the datagram.
//
// A refusal, ECONNREFUSED, is the X-Ray endpoint answering an earlier
// datagram, not this one: on a connected socket the ICMP "port unreachable"
// a datagram draws fails the next write ("This might be caused by a previous
// packet sent over the socket", udp(7)), which does not send its own. The
// earlier datagram is lost, and write sends this one again, once. A single
// refusal is transient, as when the endpoint Lambda runs next to the
// function is not listening for a moment, and goes to the debug log only.
// Exports that meet a refusal refusalsReported times in a row mean the
// endpoint keeps refusing: that run is reported once, and a write that meets
// no refusal ends it.
func (c *udpClient) write(ctx context.Context, datagram []byte) error {
	_, err := c.conn.Write(datagram)
	var refusal error
	if errors.Is(err, syscall.ECONNREFUSED) {
		refusal = err
		_, err = c.conn.Write(datagram)
	}

	c.mu.Lock()
	if refusal != nil {
		c.refused++
	} else {
		c.refused = 0
	}
	run := c.refused
	c.mu.Unlock()

	if refusal != nil {
		debug.Logger().DebugContext(ctx, "the X-Ray endpoint refused an earlier datagram", "run", run, "err", refusal)
		if run == refusalsReported {
			otel.Handle(fmt.Errorf("%w: %d datagrams in a row were refused, and are lost: %w", errRefused, run, refusal))
		}
	}
	if err != nil {
		return fmt.Errorf("send the spans to X-Ray: %w", err)
	}
	return nil
}

// report hands err to the OpenTelemetry error handler the first time cause
// is seen, and writes every occurrence to the debug log.
func (c *udpClient) report(ctx context.Context, cause string, err error) {
	debug.Logger().DebugContext(ctx, "X-Ray UDP exporter", "err", err)
	c.mu.Lock()
	if c.reported == nil {
		c.reported = map[string]bool{}
	}
	seen := c.reported[cause]
	c.reported[cause] = true
	c.mu.Unlock()
	if !seen {
		otel.Handle(fmt.Errorf("%w; further spans of the same instrumentation scope go to the debug log (POWERTOOLS_DEBUG)", err))
	}
}
