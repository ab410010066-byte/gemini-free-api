package app

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/pkoukk/tiktoken-go"
)

// tiktoken cl100k_base — GPT-4 BPE。Gemini 真 tokenizer Google 没公开，
// 但 BPE 层面规则相近，对中英混合都比 chars/4 准确得多（实测中文偏差 ±20% 内）。
//
// 加载一次到内存（~5MB），后续 Encode 每次 ~微秒级。
var (
	tokenizer     *tiktoken.Tiktoken
	tokenizerMu   sync.RWMutex
	tokenizerOnce sync.Once
	tokenizerOK   bool
)

func initTokenizer() {
	tokenizerOnce.Do(func() {
		// 默认缓存到持久化的 data/tiktoken_cache，避免 macOS 重启清空 /var/folders 导致每次冷启动重新下载
		if os.Getenv("TIKTOKEN_CACHE_DIR") == "" {
			cacheDir := filepath.Join("data", "tiktoken_cache")
			if err := os.MkdirAll(cacheDir, 0755); err == nil {
				_ = os.Setenv("TIKTOKEN_CACHE_DIR", cacheDir)
			}
		}
		t, err := tiktoken.GetEncoding("cl100k_base")
		if err != nil {
			fmt.Fprintf(os.Stderr, "[tokenizer] init failed (will fall back to chars/4): %v\n", err)
			return
		}
		tokenizerMu.Lock()
		tokenizer = t
		tokenizerOK = true
		tokenizerMu.Unlock()
	})
}

// countTokens 返回文本的近似 token 数。
// tokenizer 加载失败或仍在后台初始化时退回到 chars/4 估算。
func countTokens(s string) int {
	tokenizerMu.RLock()
	ok := tokenizerOK
	t := tokenizer
	tokenizerMu.RUnlock()
	if !ok || t == nil {
		return len(s) / 4
	}
	return len(t.Encode(s, nil, nil))
}
