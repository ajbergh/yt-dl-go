package youtube

import (
	"encoding/base64"
	"strings"

	sjson "github.com/bitly/go-simplejson"
)

type chunk struct {
	start int64
	end   int64
	data  chan []byte
}

func getChunks(totalSize, chunkSize int64) []chunk {
	var chunks []chunk

	for start := int64(0); start < totalSize; start += chunkSize {
		end := chunkSize + start - 1
		if end > totalSize-1 {
			end = totalSize - 1
		}

		chunks = append(chunks, chunk{start, end, make(chan []byte, 1)})
	}

	return chunks
}

func getFirstKeyJSON(j *sjson.Json) *sjson.Json {
	m, err := j.Map()
	if err != nil {
		return j
	}

	for key := range m {
		return j.Get(key)
	}

	return j
}

func isValidJSON(j *sjson.Json) bool {
	b, err := j.MarshalJSON()
	if err != nil {
		return false
	}

	if len(b) <= 4 {
		return false
	}

	return true
}

func sjsonIsNull(j *sjson.Json) bool {
	if j == nil {
		return true
	}
	data, err := j.MarshalJSON()
	if err != nil {
		return true
	}
	text := strings.TrimSpace(string(data))
	return text == "" || text == "null"
}

func sjsonGetText(j *sjson.Json, paths ...string) string {
	if sjsonIsNull(j) {
		return ""
	}
	if len(paths) == 0 {
		return sjsonText(j)
	}
	for _, path := range paths {
		node, ok := j.CheckGet(path)
		if !ok || sjsonIsNull(node) {
			continue
		}
		if text := sjsonText(node); text != "" {
			return text
		}
	}
	return ""
}

func sjsonText(j *sjson.Json) string {
	if sjsonIsNull(j) {
		return ""
	}
	if text, err := j.String(); err == nil {
		return text
	}
	if node, ok := j.CheckGet("simpleText"); ok && !sjsonIsNull(node) {
		if text := sjsonText(node); text != "" {
			return text
		}
	}
	if node, ok := j.CheckGet("text"); ok && !sjsonIsNull(node) {
		if text := sjsonText(node); text != "" {
			return text
		}
	}
	if p, ok := j.CheckGet("runs"); ok && !sjsonIsNull(p) {
		if items, err := p.Array(); err == nil {
			var text strings.Builder
			for i := range items {
				run := p.GetIndex(i)
				if sjsonIsNull(run) {
					continue
				}
				if textNode, ok := run.CheckGet("text"); ok && !sjsonIsNull(textNode) {
					if value, err := textNode.String(); err == nil {
						text.WriteString(value)
						continue
					}
				}
				if value := sjsonText(run); value != "" {
					text.WriteString(value)
				}
			}
			return text.String()
		}
	}
	return ""
}

func getContinuation(j *sjson.Json) string {
	return j.GetPath("continuations").
		GetIndex(0).GetPath("nextContinuationData", "continuation").MustString()
}

func base64PadEnc(str string) string {
	return base64.StdEncoding.EncodeToString([]byte(str))
}

func base64Enc(str string) string {
	return base64.RawStdEncoding.EncodeToString([]byte(str))
}
