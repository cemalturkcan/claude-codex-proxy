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
	calls := map[string]string{}
	var inspect func(json.RawMessage, string)
	inspect = func(raw json.RawMessage, tool string) {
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
			case "tool_use":
				calls[b.ID] = b.Name
			case "tool_result":
				inspect(b.Content, calls[b.ToolID])
			case "text":
				if ref, _ := reference(tool, b.Text); ref != nil {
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
	for _, m := range req.Messages {
		inspect(m.Content, "")
	}
	return (size+3)/4 + media
}
