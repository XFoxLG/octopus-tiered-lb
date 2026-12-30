package model

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRelayNetworkObserverRecordsDNSOverUDPAndTCPFallback(t *testing.T) {
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "safe body")
	}))
	defer httpServer.Close()

	udpServer, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpServer, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		_ = udpServer.Close()
		t.Fatal(err)
	}

	var udpQueries atomic.Int32
	var tcpQueries atomic.Int32
	var tcpConnections sync.WaitGroup
	udpDone := make(chan struct{})
	tcpAcceptDone := make(chan struct{})

	go func() {
		defer close(udpDone)
		buffer := make([]byte, 4096)
		for {
			length, address, readErr := udpServer.ReadFrom(buffer)
			if readErr != nil {
				return
			}
			response, responseErr := fixtureDNSResponse(buffer[:length], true)
			if responseErr != nil {
				return
			}
			udpQueries.Add(1)
			if _, writeErr := udpServer.WriteTo(response, address); writeErr != nil {
				return
			}
		}
	}()

	go func() {
		defer close(tcpAcceptDone)
		for {
			connection, acceptErr := tcpServer.Accept()
			if acceptErr != nil {
				return
			}
			tcpConnections.Add(1)
			go func() {
				defer tcpConnections.Done()
				serveFixtureDNSTCP(connection, &tcpQueries)
			}()
		}
	}()
	defer func() {
		_ = udpServer.Close()
		_ = tcpServer.Close()
		<-udpDone
		<-tcpAcceptDone
		tcpConnections.Wait()
	}()

	udpAddress := udpServer.LocalAddr().String()
	tcpAddress := tcpServer.Addr().String()
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dialer := &net.Dialer{}
			switch {
			case strings.HasPrefix(network, "udp"):
				return dialer.DialContext(ctx, "udp4", udpAddress)
			case strings.HasPrefix(network, "tcp"):
				return dialer.DialContext(ctx, "tcp4", tcpAddress)
			default:
				return nil, fmt.Errorf("unexpected DNS transport %q", network)
			}
		},
	}
	transport := &http.Transport{DialContext: (&net.Dialer{Resolver: resolver}).DialContext}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}

	observer := NewRelayNetworkObserver("direct")
	ctx, cancel := context.WithTimeout(observer.Context(context.Background()), 5*time.Second)
	defer cancel()
	port := httpServer.Listener.Addr().(*net.TCPAddr).Port
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://relay-fixture.test:%d/", port), nil)
	if err != nil {
		t.Fatal(err)
	}
	observer.Dispatch()
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	observer.Headers()
	body, err := io.ReadAll(observer.Body(response.Body))
	_ = response.Body.Close()
	if err != nil || string(body) != "safe body" {
		t.Fatalf("response body = %q, err=%v", body, err)
	}

	if udpQueries.Load() == 0 || tcpQueries.Load() == 0 {
		t.Fatalf("DNS fallback transports were not both used: UDP=%d TCP=%d", udpQueries.Load(), tcpQueries.Load())
	}
	got := observer.Snapshot()
	if got.DispatchAt == 0 || got.DNSStartAt == 0 || got.DNSEndAt == 0 || got.DialStartAt == 0 ||
		got.DialEndAt == 0 || got.HeaderFirstByteAt == 0 || got.ResponseHeadersAt == 0 || got.FirstBodyByteAt == 0 {
		t.Fatalf("DNS and HTTP phases are missing: %+v", got)
	}
	if got.DispatchAt > got.DNSStartAt || got.DNSStartAt > got.DNSEndAt || got.DNSEndAt > got.DialStartAt ||
		got.DialStartAt > got.DialEndAt || got.DialEndAt > got.HeaderFirstByteAt ||
		got.HeaderFirstByteAt > got.ResponseHeadersAt || got.ResponseHeadersAt > got.FirstBodyByteAt {
		t.Fatalf("DNS and HTTP phases were not recorded in order: %+v", got)
	}
}

func serveFixtureDNSTCP(connection net.Conn, queryCount *atomic.Int32) {
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
	for {
		var lengthPrefix [2]byte
		if _, err := io.ReadFull(connection, lengthPrefix[:]); err != nil {
			return
		}
		query := make([]byte, binary.BigEndian.Uint16(lengthPrefix[:]))
		if _, err := io.ReadFull(connection, query); err != nil {
			return
		}
		response, err := fixtureDNSResponse(query, false)
		if err != nil {
			return
		}
		queryCount.Add(1)
		frame := make([]byte, 2+len(response))
		binary.BigEndian.PutUint16(frame[:2], uint16(len(response)))
		copy(frame[2:], response)
		for len(frame) > 0 {
			written, writeErr := connection.Write(frame)
			if writeErr != nil || written == 0 {
				return
			}
			frame = frame[written:]
		}
	}
}

func fixtureDNSResponse(query []byte, truncated bool) ([]byte, error) {
	questionEnd, queryType, err := fixtureDNSQuestionEnd(query)
	if err != nil {
		return nil, err
	}
	response := append([]byte(nil), query[:questionEnd]...)
	flags := uint16(0x8080) | (binary.BigEndian.Uint16(query[2:4]) & 0x0100)
	if truncated {
		flags |= 0x0200
	}
	binary.BigEndian.PutUint16(response[2:4], flags)
	binary.BigEndian.PutUint16(response[4:6], 1)
	binary.BigEndian.PutUint16(response[6:8], 0)
	binary.BigEndian.PutUint16(response[8:10], 0)
	binary.BigEndian.PutUint16(response[10:12], 0)
	if truncated || queryType != 1 {
		return response, nil
	}

	binary.BigEndian.PutUint16(response[6:8], 1)
	answer := []byte{
		0xc0, 0x0c,
		0x00, 0x01,
		0x00, 0x01,
		0x00, 0x00, 0x00, 0x1e,
		0x00, 0x04,
		127, 0, 0, 1,
	}
	return append(response, answer...), nil
}

func fixtureDNSQuestionEnd(query []byte) (int, uint16, error) {
	if len(query) < 12 || binary.BigEndian.Uint16(query[4:6]) != 1 {
		return 0, 0, fmt.Errorf("expected one DNS question in a 12-byte-header message")
	}
	position := 12
	for {
		if position >= len(query) {
			return 0, 0, fmt.Errorf("DNS question name ended unexpectedly")
		}
		labelLength := int(query[position])
		position++
		if labelLength == 0 {
			break
		}
		if labelLength&0xc0 != 0 || position+labelLength > len(query) {
			return 0, 0, fmt.Errorf("DNS question name is malformed")
		}
		position += labelLength
	}
	if position+4 > len(query) {
		return 0, 0, fmt.Errorf("DNS question type and class ended unexpectedly")
	}
	return position + 4, binary.BigEndian.Uint16(query[position : position+2]), nil
}
