package main

import (
	"encoding/base64"
	"encoding/json"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"strings"
)

func estimateTokens(req Request, size int) int {
	media := 0
	calls := map[string]block{}
	var inspect func(json.RawMessage, block)
	inspect = func(raw json.RawMessage, tool block) {
		items, _ := blocks(raw)
		for _, b := range items {
			switch b.Type {
			case "image":
				data := b.Source.Data
				size -= len(data)
				cfg, _, err := image.DecodeConfig(base64.NewDecoder(base64.StdEncoding, strings.NewReader(data)))
				if err == nil {
					media += ((cfg.Width + 31) / 32) * ((cfg.Height + 31) / 32)
				} else {
					media += 1024
				}
			case "thinking":
				if strings.HasPrefix(b.Signature, carrierPrefix) {
					size -= len(b.Signature)
				}
			case "tool_use":
				calls[b.ID] = b
			case "tool_result":
				tool := calls[b.ToolID]
				if b.IsError {
					tool = block{}
				}
				inspect(b.Content, tool)
				delete(calls, b.ToolID)
			case "text":
				for _, marker := range mediaAttachments(tool, b.Text) {
					if record, err := loadMediaRecord(marker); err == nil {
						media += mediaTokens(record)
					}
				}
			}
		}
	}
	for _, m := range req.Messages {
		inspect(m.Content, block{})
	}
	return (max(size, 0)+3)/4 + media
}

func mediaTokens(record *mediaRecord) int {
	tokens := 0
	if record.Sound {
		tokens += int(math.Ceil(record.Duration * 10))
	}
	if record.Tool == "watch" {
		tokens += int(math.Ceil(record.Duration/math.Max(0.5, record.Duration/32))) * 510
	}
	return tokens
}
