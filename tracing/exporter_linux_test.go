package tracing

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"golang.org/x/sys/unix"
)

// The tests of this file need Linux's UDP: on a connected socket, the ICMP
// "port unreachable" an earlier datagram drew makes the next write fail
// with ECONNREFUSED (udp(7)), as Lambda's X-Ray endpoint does when it
// refuses a datagram.

// namedSpans returns a request holding one span called name.
func namedSpans(name string) []*tracepb.ResourceSpans {
	request := sampleResourceSpans()
	sampleSpan(request).Name = name
	return request
}

// awaitRefusal waits until the socket holds the error of a refused datagram.
// poll(2) reports it as POLLERR without clearing it, so the next write still
// fails with it.
func awaitRefusal(t *testing.T, conn *net.UDPConn) {
	t.Helper()
	raw, err := conn.SyscallConn()
	require.NoError(t, err)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var revents int16
		require.NoError(t, raw.Control(func(fd uintptr) {
			fds := []unix.PollFd{{Fd: int32(fd)}} //nolint:gosec // a file descriptor fits an int32
			if _, err := unix.Poll(fds, 10); err == nil {
				revents = fds[0].Revents
			}
		}))
		if revents&unix.POLLERR != 0 {
			return
		}
	}
	t.Fatal("the endpoint never refused the datagram")
}

// reopen listens again on the address of a closed listener.
func reopen(t *testing.T, address net.Addr) *net.UDPConn {
	t.Helper()
	udp, ok := address.(*net.UDPAddr)
	require.True(t, ok)
	listener, err := net.ListenUDP("udp4", udp)
	require.NoError(t, err)
	closeAtCleanup(t, listener.Close)
	return listener
}

func TestUDPExporterSendsAgainAfterASingleRefusal(t *testing.T) { //nolint:paralleltest // it replaces the OpenTelemetry error handler
	reports := captureExporterReports(t)
	listener, client := udpEndpoint(t)
	address := listener.LocalAddr()

	// The endpoint is down for one datagram: it is refused, and lost.
	require.NoError(t, listener.Close())
	require.NoError(t, client.UploadTraces(context.Background(), namedSpans("refused")))
	awaitRefusal(t, client.conn)
	listener = reopen(t, address)

	// The next write fails with the refusal of the earlier datagram, without
	// sending its own; the exporter sends it again.
	require.NoError(t, client.UploadTraces(context.Background(), namedSpans("after the refusal")))
	assert.Equal(t, "after the refusal",
		sampleSpan(decodeRequest(t, receiveDatagram(t, listener)).GetResourceSpans()).GetName())
	assert.Empty(t, reports.errs, "a single refusal is transient: nothing is reported")
}

func TestUDPExporterReportsRefusalsInARowOncePerRun(t *testing.T) { //nolint:paralleltest // it replaces the OpenTelemetry error handler
	reports := captureExporterReports(t)
	listener, client := udpEndpoint(t)
	address := listener.LocalAddr()
	upload := func(name string) {
		t.Helper()
		require.NoError(t, client.UploadTraces(context.Background(), namedSpans(name)))
	}

	// The endpoint stays down: every datagram is refused.
	require.NoError(t, listener.Close())
	upload("first")
	for _, name := range []string{"second", "third", "fourth"} {
		awaitRefusal(t, client.conn)
		upload(name)
	}
	refused := reports.matching(errRefused)
	require.Len(t, refused, 1, "the second refusal in a row is reported, the later ones are not")
	assert.Contains(t, refused[0].Error(), "connection refused")

	// The endpoint is back: the run of refusals ends with the first write that
	// finds none, and a later single refusal is transient again.
	awaitRefusal(t, client.conn)
	listener = reopen(t, address)
	upload("fifth") // finds the refusal of "fourth"
	upload("sixth") // finds none
	for _, want := range []string{"fifth", "sixth"} {
		assert.Equal(t, want, sampleSpan(decodeRequest(t, receiveDatagram(t, listener)).GetResourceSpans()).GetName())
	}

	require.NoError(t, listener.Close())
	upload("seventh")
	awaitRefusal(t, client.conn)
	listener = reopen(t, address)
	upload("eighth")
	assert.Equal(t, "eighth", sampleSpan(decodeRequest(t, receiveDatagram(t, listener)).GetResourceSpans()).GetName())
	assert.Len(t, reports.matching(errRefused), 1)
}
