package helps

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func reportedTTLCount(value int64) *int64 { return &value }

func TestParseClaudeUsageCacheCreationTTL(t *testing.T) {
	tests := []struct {
		name                 string
		cache                string
		fiveMinutes, oneHour *int64
	}{
		{"missing", "", nil, nil},
		{"both", `,"cache_creation":{"ephemeral_5m_input_tokens":10,"ephemeral_1h_input_tokens":20}`, reportedTTLCount(10), reportedTTLCount(20)},
		{"explicit zero", `,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}`, reportedTTLCount(0), reportedTTLCount(0)},
		{"partial", `,"cache_creation":{"ephemeral_1h_input_tokens":20}`, nil, reportedTTLCount(20)},
		{"negative raw observation", `,"cache_creation":{"ephemeral_5m_input_tokens":-2,"ephemeral_1h_input_tokens":32}`, reportedTTLCount(-2), reportedTTLCount(32)},
		{"inconsistent raw observation", `,"cache_creation":{"ephemeral_5m_input_tokens":40,"ephemeral_1h_input_tokens":50}`, reportedTTLCount(40), reportedTTLCount(50)},
		{"exact int64", `,"cache_creation":{"ephemeral_5m_input_tokens":9223372036854775807,"ephemeral_1h_input_tokens":-9223372036854775808}`, reportedTTLCount(9223372036854775807), reportedTTLCount(-9223372036854775808)},
		{"null", `,"cache_creation":{"ephemeral_5m_input_tokens":null,"ephemeral_1h_input_tokens":null}`, nil, nil},
		{"wrong type", `,"cache_creation":{"ephemeral_5m_input_tokens":"10","ephemeral_1h_input_tokens":true}`, nil, nil},
		{"fraction", `,"cache_creation":{"ephemeral_5m_input_tokens":1.5,"ephemeral_1h_input_tokens":2.5}`, nil, nil},
		{"overflow", `,"cache_creation":{"ephemeral_5m_input_tokens":9223372036854775808,"ephemeral_1h_input_tokens":-9223372036854775809}`, nil, nil},
		{"unrelated aliases", `,"ephemeral_5m_input_tokens":10,"cache_creation":{"ephemeral_1h_tokens":20}`, nil, nil},
	}
	base := `{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":7,"cache_creation_input_tokens":30%s}`
	wantBase := ParseClaudeUsage([]byte(`{"usage":` + fmt.Sprintf(base, "") + `}`))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := fmt.Sprintf(base, tt.cache)
			for _, source := range []string{"response", "stream usage", "stream message usage"} {
				t.Run(source, func(t *testing.T) {
					var detail usage.Detail
					switch source {
					case "response":
						detail = ParseClaudeUsage([]byte(`{"usage":` + node + `}`))
					case "stream usage":
						var ok bool
						detail, ok = ParseClaudeStreamUsage([]byte(`data: {"type":"message_delta","usage":` + node + `}`))
						if !ok {
							t.Fatal("stream usage missing")
						}
					case "stream message usage":
						var ok bool
						detail, ok = ParseClaudeStreamUsage([]byte(`data: {"type":"message_start","message":{"usage":` + node + `}}`))
						if !ok {
							t.Fatal("message usage missing")
						}
					}
					if !reflect.DeepEqual(detail.CacheCreation5mTokens, tt.fiveMinutes) || !reflect.DeepEqual(detail.CacheCreation1hTokens, tt.oneHour) {
						t.Fatalf("TTL counts = %v/%v, want %v/%v", detail.CacheCreation5mTokens, detail.CacheCreation1hTokens, tt.fiveMinutes, tt.oneHour)
					}
					detail.CacheCreation5mTokens, detail.CacheCreation1hTokens = nil, nil
					// Upstream now also exposes normalized structured cache metadata.
					// This assertion compares aggregate token accounting only.
					detail.CacheDetails = nil
					if !reflect.DeepEqual(detail, wantBase) || detail.TotalTokens != 52 {
						t.Fatalf("TTL reporting changed total/accounting: %+v, want %+v", detail, wantBase)
					}
				})
			}
		})
	}
	// A TTL count does not supply the absent aggregate cache-creation count.
	detail := ParseClaudeUsage([]byte(`{"usage":{"input_tokens":10,"output_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":30}}}`))
	if detail.CacheCreationTokens != 0 || detail.TotalTokens != 15 || detail.CacheCreation1hTokens != nil {
		t.Fatalf("inferred missing counters: %+v", detail)
	}
}

func TestClaudeStreamCacheCreationTTLAndReporterSnapshots(t *testing.T) {
	for _, pluginExecutor := range []bool{false, true} {
		t.Run(fmt.Sprintf("pluginExecutor=%t", pluginExecutor), func(t *testing.T) {
			var buffer StreamUsageBuffer
			observe := func(line string) {
				if pluginExecutor {
					ObservePluginExecutorStreamUsage("claude", []byte(line), &buffer)
				} else {
					buffer.ObserveClaudeStream([]byte(line))
				}
			}
			observe(`data: {"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":1,"cache_read_input_tokens":7,"cache_creation_input_tokens":30,"cache_creation":{"ephemeral_5m_input_tokens":10,"ephemeral_1h_input_tokens":20}}}}`)
			observe(`data: {"type":"message_delta","usage":{"output_tokens":5}}`)
			detail, ok := buffer.Detail()
			if !ok || detail.CacheCreation5mTokens == nil || *detail.CacheCreation5mTokens != 10 || detail.CacheCreation1hTokens == nil || *detail.CacheCreation1hTokens != 20 || detail.TotalTokens != 52 {
				t.Fatalf("omitted stream counters lost: %+v", detail)
			}
			*detail.CacheCreation5mTokens = 99
			observe(`data: {"type":"message_delta","usage":{"output_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":0}}}`)
			detail, _ = buffer.Detail()
			if detail.CacheCreation5mTokens == nil || *detail.CacheCreation5mTokens != 0 || *detail.CacheCreation1hTokens != 20 || detail.TotalTokens != 52 {
				t.Fatalf("explicit zero or retained TTL lost: %+v", detail)
			}
			reporter := &UsageReporter{provider: "claude", model: "claude-opus-5"}
			record := reporter.buildRecord(detail, false)
			if !reflect.DeepEqual(record.Detail, detail) {
				t.Fatalf("reporter dropped TTL fields: %+v", record.Detail)
			}
			*record.Detail.CacheCreation1hTokens = 99
			*detail.CacheCreation5mTokens = 99
			stored, _ := buffer.Detail()
			if *stored.CacheCreation5mTokens != 0 || *stored.CacheCreation1hTokens != 20 || *detail.CacheCreation1hTokens != 20 {
				t.Fatal("reporter or returned snapshot mutated source")
			}
		})
	}
}

func TestMergeStreamUsageDetailCacheCreationTTLDoesNotAlias(t *testing.T) {
	existing := usage.Detail{CacheCreation5mTokens: reportedTTLCount(5), CacheCreation1hTokens: reportedTTLCount(25)}
	update := usage.Detail{CacheCreation5mTokens: reportedTTLCount(-1)}
	merged := MergeStreamUsageDetail(existing, update)
	if *merged.CacheCreation5mTokens != -1 || *merged.CacheCreation1hTokens != 25 {
		t.Fatalf("reported update or missing TTL lost: %+v", merged)
	}
	*merged.CacheCreation5mTokens, *merged.CacheCreation1hTokens = 99, 99
	if *existing.CacheCreation5mTokens != 5 || *existing.CacheCreation1hTokens != 25 || *update.CacheCreation5mTokens != -1 {
		t.Fatal("merged counts alias inputs")
	}
}

func TestMergeStreamUsageDetailChangedCacheCreationLeavesOmittedTTLUnknown(t *testing.T) {
	existing := usage.Detail{CacheCreationTokens: 30, CacheCreation5mTokens: reportedTTLCount(5), CacheCreation1hTokens: reportedTTLCount(25)}
	for _, update := range []usage.Detail{
		{CacheCreationTokens: 40},
		{CacheCreationTokens: 40, CacheCreation5mTokens: reportedTTLCount(15)},
	} {
		merged := MergeStreamUsageDetail(existing, update)
		if !reflect.DeepEqual(merged.CacheCreation5mTokens, update.CacheCreation5mTokens) || merged.CacheCreation1hTokens != nil {
			t.Fatalf("stale split retained after aggregate changed: %+v", merged)
		}
	}
}
