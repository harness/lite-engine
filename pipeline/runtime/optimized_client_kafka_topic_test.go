// Copyright 2026 Harness Inc. All rights reserved.
// Use of this source code is governed by the Polyform License
// that can be found in the LICENSE file.

package runtime

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/harness/lite-engine/api"
	"github.com/harness/lite-engine/logstream"
	"github.com/harness/lite-engine/logstream/remote"
	"github.com/stretchr/testify/require"
)

func TestGetReplacerWithOptimizedClientFromEnvs_WritesKafkaTopicHeader(t *testing.T) {
	tests := []struct {
		name string
		envs map[string]string
		want string
	}{
		{
			name: "metrics topic",
			envs: map[string]string{remote.CustomKafkaTopicEnv: "ai-verify-metrics-data"},
			want: "ai-verify-metrics-data",
		},
		{
			name: "logs topic",
			envs: map[string]string{remote.CustomKafkaTopicEnv: "ai-verify-logs-data"},
			want: "ai-verify-logs-data",
		},
		{
			name: "absent env",
			envs: map[string]string{"OTHER": "x"},
		},
		{
			name: "invalid topic ignored",
			envs: map[string]string{remote.CustomKafkaTopicEnv: "harness-logs"},
		},
		{
			name: "nil envs",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertOptimizedWriterKafkaTopic(t, tc.want, func(cfg *api.LogConfig) logstream.Writer {
				return GetReplacerWithOptimizedClientFromEnvs(cfg, "log-key", "step", nil, tc.envs)
			})
		})
	}
}

func TestGetReplacerWithOptimizedClient_DelegatesWithNilEnvs(t *testing.T) {
	assertOptimizedWriterKafkaTopic(t, "", func(cfg *api.LogConfig) logstream.Writer {
		return GetReplacerWithOptimizedClient(cfg, "log-key", "step", nil)
	})
}

func assertOptimizedWriterKafkaTopic(t *testing.T, wantTopic string, newWriter func(*api.LogConfig) logstream.Writer) {
	t.Helper()

	var mu sync.Mutex
	var putTopics []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			mu.Lock()
			putTopics = append(putTopics, r.Header.Get("X-Kafka-Topic"))
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	cfg := &api.LogConfig{
		URL:               server.URL,
		AccountID:         "acct",
		Token:             "tok",
		IndirectUpload:    true,
		SkipOpeningStream: true,
		SkipClosingStream: true,
	}
	writer := newWriter(cfg)
	require.NoError(t, writer.Open())
	_, err := writer.Write([]byte("plugin stdout\n"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, putTopics)
	for _, topic := range putTopics {
		require.Equal(t, wantTopic, topic)
	}
}
