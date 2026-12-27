package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexfunding"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	exec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestCodexFundingNoTransportReplay(t *testing.T) {
	t.Setenv("CLIPROXY_CODEX_FUNDING_REQUIRED", "1")
	for _, status := range []int{400, 415, 307, 308, 401, 429, 500, 0} {
		ctx := exec.NextSelectionAttempt(exec.WithRequestExecutionID(context.Background(), "r"))
		nonce := codexfunding.SendID(ctx)
		pick := pluginapi.SchedulerPickRequest{CodexSendID: nonce, RequestID: "r", Attempt: 1}
		reply := pluginapi.SchedulerPickResponse{Handled: true, AuthID: "a", CodexFunding: "credit", CodexWindowID: "w", CodexCreditReservation: &pluginapi.CodexCreditReservation{RequestID: "r", AuthID: "a", Provider: "codex", WindowID: "w", SendID: nonce, ReservationID: nonce, Attempt: 1, ExpiresAtUnix: time.Now().Add(time.Minute).Unix()}}
		if err := codexfunding.Bind(ctx, pick, reply, "a", "codex", http.Header{"X-T3-Allow-Credits": {"1"}}); err != nil {
			t.Fatal(err)
		}
		a := &auth.Auth{ID: "a", Provider: "codex"}
		if _, err := (&CodexWebsocketsExecutor{}).Execute(ctx, a, exec.Request{}, exec.Options{}); !errors.Is(err, codexfunding.ErrDenied) {
			t.Fatal("WS allowed")
		}
		if _, err := (&CodexWebsocketsExecutor{}).ExecuteStream(ctx, a, exec.Request{}, exec.Options{}); !errors.Is(err, codexfunding.ErrDenied) {
			t.Fatal("WS stream allowed")
		}
		calls := 0
		client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.GetBody != nil {
				t.Fatal("replayable body")
			}
			if status == 0 {
				return nil, io.ErrUnexpectedEOF
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://invalid.test/replay"}}, Body: http.NoBody}, nil
		})}
		plain := []byte("{}")
		wire := codexCompressedResponse(t, "zstd", plain)
		for i := range 2 {
			r, _ := http.NewRequestWithContext(ctx, "POST", "https://invalid.test/inference", bytes.NewReader(wire))
			r.Header.Set("Content-Encoding", "zstd")
			resp, err := doCodexRequest(client, r, a, plain, nil, nil)
			if resp != nil {
				resp.Body.Close()
			}
			if i == 1 && !errors.Is(err, codexfunding.ErrDenied) {
				t.Fatal("model fallback or auth refresh replay")
			}
		}
		if calls != 1 {
			t.Fatalf("status %d sent %d", status, calls)
		}
	}
}
