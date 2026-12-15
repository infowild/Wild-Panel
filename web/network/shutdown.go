package network

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

const httpShutdownTimeout = 10 * time.Second

// ShutdownHTTP drains active requests before releasing the HTTP listener.
func ShutdownHTTP(server *http.Server, listener net.Listener) error {
	var err error
	if server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
		defer cancel()
		if err = server.Shutdown(ctx); err != nil {
			err = errors.Join(err, server.Close())
		}
	}
	// Serve may not have registered the listener yet if Stop raced startup.
	if listener != nil {
		if closeErr := listener.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			err = errors.Join(err, closeErr)
		}
	}
	return err
}
