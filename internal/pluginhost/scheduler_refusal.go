package pluginhost

import (
	"context"
	"errors"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

// schedulerRefusalTimeout is longer than the 10 seconds the quota router waits for
// its own result, so that the router's answer wins.
const schedulerRefusalTimeout = 15 * time.Second

// RetryRefusal asks the active scheduler plugin what a request refused for the
// subscription gets. It reports true if the request is answered with a 503 that the
// client repeats, and false if the refusal of the provider stands: no plugin, a plugin
// without this call, a failed or a late one.
//
// While a plugin is replaced, the old one is closed or drained. The new one decides
// when the client repeats the request, because a passed refusal would end the turn.
func (h *Host) RetryRefusal(ctx context.Context, req pluginapi.SchedulerRefusalRequest) (retry bool) {
	record := h.schedulerRecord()
	if record == nil || record.plugin.Capabilities.SchedulerRefusal == nil {
		return false
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "SchedulerRefusal.Refusal", recovered)
			retry = false
		}
	}()
	callCtx, cancel := context.WithTimeout(ctx, h.refusalTimeout())
	defer cancel()
	resp, errCall := record.plugin.Capabilities.SchedulerRefusal.Refusal(callCtx, req)
	if errCall == nil {
		return resp.Action == pluginapi.SchedulerRefusalRetry
	}
	if ctx.Err() != nil {
		// The client is gone. A cooldown from its refusal could outlive the reset it waited for.
		return true
	}
	var pluginErr rpcError
	if errors.Is(errCall, errPluginClientClosed) || (errors.As(errCall, &pluginErr) && pluginErr.Code == "plugin_quiesced") {
		return true
	}
	log.WithField("plugin_id", record.id).WithError(errCall).Warn("pluginhost: scheduler refusal call failed")
	return false
}

func (h *Host) refusalTimeout() time.Duration {
	if h.schedulerRefusalTimeout > 0 {
		return h.schedulerRefusalTimeout
	}
	return schedulerRefusalTimeout
}
