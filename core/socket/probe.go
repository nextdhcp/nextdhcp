package socket

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"
)

var (
	// probeRequests is how many requests a probe sends, probeInterval apart,
	// so that a lost request or answer doesn't make it miss a device. It
	// decides that no device uses the address a probeInterval after the last
	// request.
	probeRequests = 3
	probeInterval = time.Second / 3
)

// probe reports whether conn reads an answer to request, which it sends to the
// address to until then, probeRequests times. isAnswer tells whether a packet
// that conn read from the address from is one.
//
// It fails, instead of reporting that there's no answer, if it can't send the
// requests or read the answers, or if ctx is done before it decides.
func probe(ctx context.Context, conn net.PacketConn, to net.Addr, request []byte, isAnswer func(packet []byte, from net.Addr) bool) (bool, error) {
	buf := make([]byte, 1500)
	for range probeRequests {
		if err := ctx.Err(); err != nil {
			return false, err
		}

		if _, err := conn.WriteTo(request, to); err != nil {
			return false, fmt.Errorf("failed to send the request: %w", err)
		}

		if err := conn.SetReadDeadline(time.Now().Add(probeInterval)); err != nil {
			return false, err
		}

		for {
			n, from, err := conn.ReadFrom(buf)
			if n > 0 && isAnswer(buf[:n], from) {
				return true, nil
			}

			if errors.Is(err, os.ErrDeadlineExceeded) {
				break
			}

			if err != nil {
				return false, fmt.Errorf("failed to read the answers: %w", err)
			}
		}
	}

	return false, ctx.Err()
}
