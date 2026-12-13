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
				for _, a := range mediaAttachments(tool, b.Text) {
					if ref, _ := reference(a.name, a.marker); ref != nil {
						if ref.Sound {
							media += int(math.Ceil(ref.Duration * 10))
						}
						if ref.Tool == "watch" {
							media += int(math.Ceil(math.Min(32, ref.Duration*2))) * 510
						}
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
