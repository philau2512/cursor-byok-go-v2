package forwarder

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"cursor/gen/agentv1"
	modeladapter "cursor/internal/backend/agent/model"
)

// newChunkBenchmarkStream dựng một active stream đã đăng ký trong broker để đo đường
// per-chunk thật: applyProviderModelEvent + broker.Publish.
func newChunkBenchmarkStream(b *testing.B) (*Service, *ActiveStream) {
	b.Helper()
	broker := NewStreamBroker()
	stream, err := broker.OpenStream("request-bench", "conversation-bench", 1, "model", "model", agentv1.AgentMode_AGENT_MODE_AGENT, "prompt")
	if err != nil {
		b.Fatalf("OpenStream() error = %v", err)
	}
	if stream == nil {
		b.Fatal("OpenStream() returned nil stream")
	}
	service := &Service{broker: broker, projector: NewHistoryProjector()}
	return service, stream
}

// BenchmarkProviderTextDeltaChunk đo chi phí XỬ LÝ MỘT CHUNK đơn lẻ khi accumulator
// gần như rỗng: khoá stream.mu, cộng chuỗi, publish backlog.
func BenchmarkProviderTextDeltaChunk(b *testing.B) {
	service, stream := newChunkBenchmarkStream(b)
	chunk := strings.Repeat("x", 40)
	b.ReportAllocs()
	for b.Loop() {
		stream.providerTextBuffer = stream.providerTextBuffer[:0]
		if err := service.applyProviderModelEvent(stream, modeladapter.ModelEvent{
			Kind:       modeladapter.ModelEventKindTextDelta,
			Text:       chunk,
			OccurredAt: time.Now().UTC(),
		}); err != nil {
			b.Fatalf("applyProviderModelEvent() error = %v", err)
		}
	}
}

// BenchmarkProviderTextDeltaLongResponse đo tổng chi phí gom chunk cho CẢ một response
// dài chunkCount chunk. Trước khi đổi sang buffer, chi phí này là O(n^2); throughput
// (MB/s) phải gần như không đổi theo độ dài response sau khi sửa.
func BenchmarkProviderTextDeltaLongResponse(b *testing.B) {
	for _, chunkCount := range []int{64, 512, 2048, 8192} {
		b.Run(fmt.Sprintf("response=%d-chunks", chunkCount), func(b *testing.B) {
			service, stream := newChunkBenchmarkStream(b)
			chunk := strings.Repeat("x", 40)
			b.ReportAllocs()
			b.SetBytes(int64(chunkCount * len(chunk)))
			for b.Loop() {
				stream.resetProviderAccumulatedOutput()
				stream.Backlog = nil
				for index := 0; index < chunkCount; index++ {
					if err := service.applyProviderModelEvent(stream, modeladapter.ModelEvent{
						Kind:       modeladapter.ModelEventKindTextDelta,
						Text:       chunk,
						OccurredAt: time.Now().UTC(),
					}); err != nil {
						b.Fatalf("applyProviderModelEvent() error = %v", err)
					}
				}
				if got := len(stream.providerAccumulatedText()); got != chunkCount*len(chunk) {
					b.Fatalf("accumulated length = %d, want %d", got, chunkCount*len(chunk))
				}
			}
		})
	}
}

// seedBenchmarkConversation ghi entryCount entry payloadSize byte mỗi entry.
func seedBenchmarkConversation(b *testing.B, store *ConversationFileStore, entryCount int, payloadSize int) {
	b.Helper()
	payload := fmt.Sprintf(`{"role":"user","text":%q}`, strings.Repeat("p", payloadSize))
	entries := make([]HistoryEntry, 0, entryCount)
	for index := 0; index < entryCount; index++ {
		entries = append(entries, HistoryEntry{
			TurnSeq:   int64(index/4 + 1),
			RequestID: fmt.Sprintf("request-%d", index/4),
			Role:      "user",
			Kind:      "user_message",
			Payload:   []byte(payload),
			CreatedAt: time.Now().UTC(),
		})
	}
	if _, _, err := store.AppendEntries("conversation-bench", entries); err != nil {
		b.Fatalf("AppendEntries() seed error = %v", err)
	}
}

// BenchmarkStoreAppendOneEntry đo chi phí nối MỘT entry khi transcript đã có N entry.
// Đây là đường chạy mỗi lần flush assistant text trong turn.
func BenchmarkStoreAppendOneEntry(b *testing.B) {
	newEntry := func(index int) []HistoryEntry {
		return []HistoryEntry{{
			TurnSeq:   int64(index/4 + 1),
			RequestID: fmt.Sprintf("request-%d", index/4),
			Role:      "user",
			Kind:      "user_message",
			Payload:   []byte(`{"role":"user","text":"fresh"}`),
			CreatedAt: time.Now().UTC(),
		}}
	}
	for _, entryCount := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprintf("entries=%d", entryCount), func(b *testing.B) {
			store := NewConversationFileStore(b.TempDir())
			seedBenchmarkConversation(b, store, entryCount, 512)
			b.ReportAllocs()
			for index := 0; b.Loop(); index++ {
				if _, _, err := store.AppendEntries("conversation-bench", newEntry(index)); err != nil {
					b.Fatalf("AppendEntries() error = %v", err)
				}
			}
		})
	}
}

// BenchmarkStoreMetadataSyncOnly đo chi phí một lượt sync metadata KHÔNG đổi nội dung
// (đã được chặn ghi) ở các cỡ transcript khác nhau: phần còn lại là CPU quét entries.
func BenchmarkStoreMetadataSyncOnly(b *testing.B) {
	for _, entryCount := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprintf("noop entries=%d", entryCount), func(b *testing.B) {
			store := NewConversationFileStore(b.TempDir())
			seedBenchmarkConversation(b, store, entryCount, 512)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := store.SyncConversationMetadata("conversation-bench", func(*ConversationFile) error { return nil }); err != nil {
					b.Fatalf("SyncConversationMetadata() error = %v", err)
				}
			}
		})
		b.Run(fmt.Sprintf("changed entries=%d", entryCount), func(b *testing.B) {
			store := NewConversationFileStore(b.TempDir())
			seedBenchmarkConversation(b, store, entryCount, 512)
			b.ReportAllocs()
			for index := 0; b.Loop(); index++ {
				if _, err := store.SyncConversationMetadata("conversation-bench", func(item *ConversationFile) error {
					item.TokenDetailsUsedTokens = uint32(index % 1000)
					return nil
				}); err != nil {
					b.Fatalf("SyncConversationMetadata() error = %v", err)
				}
			}
		})
	}
}

// BenchmarkStoreColdRead đo chi phí đọc transcript khi cache trống (process mới hoặc
// bị evict qua maxCachedConversations).
func BenchmarkStoreColdRead(b *testing.B) {
	for _, entryCount := range []int{1000, 5000} {
		b.Run(fmt.Sprintf("entries=%d", entryCount), func(b *testing.B) {
			directory := b.TempDir()
			seedStore := NewConversationFileStore(directory)
			seedBenchmarkConversation(b, seedStore, entryCount, 512)
			b.ReportAllocs()
			b.ResetTimer()
			for iteration := 0; b.Loop(); iteration++ {
				store := NewConversationFileStore(directory)
				if _, err := store.LoadConversation("conversation-bench"); err != nil {
					b.Fatalf("LoadConversation() error = %v", err)
				}
			}
		})
	}
}
