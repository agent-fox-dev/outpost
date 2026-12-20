package cli

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// reconnectAfter is how long the events command waits before it follows
// the stream again once the server ended it.
const reconnectAfter = time.Second

// newEventsCmd returns `outpost events`, which prints each event the
// caller may see as one JSON line until interrupted.
func newEventsCmd() *cobra.Command {
	var after string
	var task int64
	cmd := &cobra.Command{
		Use:   "events",
		Short: "Follow the events you may see, one JSON object per line, until interrupted",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := apikit.CLIClientFromCmd(cmd)
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			hc, err := streamClient(cmd)
			if err != nil {
				return apikit.CLIHandleError(cmd, apikit.NewCLIError(2, err.Error()))
			}
			target := strings.TrimRight(client.EndpointURL(), "/") + "/api/v1/events"
			if cmd.Flags().Changed("task") {
				target += "?" + url.Values{"task": {strconv.FormatInt(task, 10)}}.Encode()
			}
			ctx := cmd.Context()
			last := after
			connected := false
			for {
				err := readStream(ctx, hc, target, client.APIKey(), last, func(id string, data []byte) error {
					// A block without data is the stream's position alone.
					if data != nil {
						if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\n", data); err != nil {
							return err
						}
					}
					if id != "" {
						last = id
					}
					return nil
				}, func() { connected = true })
				if ctx.Err() != nil {
					return nil
				}
				var refused *apikit.APIError
				if errors.As(err, &refused) || (err != nil && !connected) {
					return apikit.CLIHandleError(cmd, err)
				}
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(reconnectAfter):
				}
			}
		},
	}
	cmd.Flags().StringVar(&after, "after", "", "print the events after this event id, instead of only new ones")
	cmd.Flags().Int64Var(&task, "task", 0, "print only this task's events")
	return cmd
}

// streamClient is an HTTP client without a timeout, trusting the system's
// certificate authorities and those of --ca-file, else AK_CA_FILE: apikit's
// own client has no streaming call.
func streamClient(cmd *cobra.Command) (*http.Client, error) {
	caFile, _ := cmd.Flags().GetString("ca-file")
	if caFile == "" {
		caFile = os.Getenv("AK_CA_FILE")
	}
	if caFile == "" {
		return &http.Client{}, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("reading the CA file: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("the CA file %s holds no certificate", caFile)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: transport}, nil
}

// readStream reads GET /events after the id last (none: new events only)
// and hands each event's id and data line to emit until the stream ends; a
// block with an id and no data is handed over with nil data.
// A refusal is an *apikit.APIError with the envelope's message.
func readStream(ctx context.Context, hc *http.Client, target, key, last string, emit func(id string, data []byte) error, opened func()) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if last != "" {
		req.Header.Set("Last-Event-ID", last)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		var env struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		msg := http.StatusText(resp.StatusCode)
		if json.Unmarshal(body, &env) == nil && env.Error.Message != "" {
			msg = env.Error.Message
		}
		return &apikit.APIError{Code: resp.StatusCode, Message: msg}
	}
	opened()
	r := bufio.NewReaderSize(resp.Body, 1<<16)
	var id string
	var data []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			switch {
			case len(data) > 0:
				if err := emit(id, []byte(strings.Join(data, "\n"))); err != nil {
					return err
				}
			case id != "":
				if err := emit(id, nil); err != nil {
					return err
				}
			}
			id, data = "", nil
		case strings.HasPrefix(line, "id:"):
			id = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
}
