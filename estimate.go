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

func requestEstimate(req Request) int {
	return estimateTokens(req, contentBytes(req))
}

func contentBytes(req Request) int {
	size := 0
	compacted := func(raw json.RawMessage) int {
		c, _ := compactJSON(raw)
		return len(c)
	}
	tool := func(t Tool) int { return len(t.Name) + len(t.Description) + compacted(t.Schema) }
	for _, t := range req.Tools {
		if usableTool(t) {
			size += tool(t)
		}
	}
	system, _ := blocks(req.System)
	for _, b := range system {
		size += len(b.Text)
	}
	var walk func(json.RawMessage)
	walk = func(raw json.RawMessage) {
		items, _ := blocks(raw)
		for _, b := range items {
			switch {
			case b.Type == "text":
				size += len(b.Text)
			case b.Type == "thinking":
				size += len(b.Thinking)
			case b.Type == "tool_use", b.Type == "server_tool_use":
				size += len(b.Name) + compacted(b.Input)
			case b.Type == "tool_result":
				walk(b.Content)
			case b.Type == "document":
				size += len(documentText(b))
			case b.Type == "tool_reference":
				size += len(b.ToolName)
			case b.Type == "tool_addition":
				size += tool(b.Tool)
			case serverToolResult.MatchString(b.Type):
				size += len(serverResultText(b))
			}
		}
	}
	for _, m := range req.Messages {
		walk(m.Content)
	}
	return size
}

func estimateTokens(req Request, size int) int {
	media := 0
	var inspect func(json.RawMessage)
	inspect = func(raw json.RawMessage) {
		items, _ := blocks(raw)
		for _, b := range items {
			switch b.Type {
			case "image":
				cfg, _, err := image.DecodeConfig(base64.NewDecoder(base64.StdEncoding, strings.NewReader(b.Source.Data)))
				if err == nil {
					media += ((cfg.Width + 31) / 32) * ((cfg.Height + 31) / 32)
				} else {
					media += 1024
				}
			case "tool_result":
				inspect(b.Content)
			}
		}
	}
	items := make([][]block, len(req.Messages))
	for i, m := range req.Messages {
		inspect(m.Content)
		items[i], _ = blocks(m.Content)
	}
	var records []*mediaRecord
	for _, pair := range planCalls(req.Messages, items).answered(len(req.Messages)) {
		call, result := pair[0], pair[1]
		if result.IsError {
			continue
		}
		parts, _ := blocks(result.Content)
		for _, part := range parts {
			if part.Type != "text" {
				continue
			}
			for _, marker := range mediaAttachments(call, part.Text) {
				if record, err := loadMediaRecord(marker); err == nil {
					records = append(records, record)
				}
			}
		}
	}
	planned := make([][]float64, len(records))
	for i, record := range records {
		planned[i] = plannedSegments(record)
	}
	for i, keep := range allotAudio(planned) {
		media += mediaTokens(records[i], planned[i][:keep])
	}
	return (max(size, 0)+3)/4 + media
}

func plannedSegments(record *mediaRecord) []float64 {
	if !record.Sound {
		return nil
	}
	var segments []float64
	for left := record.soundEnd() - float64(record.Start); left > 0; left -= mediaSegment {
		segments = append(segments, math.Min(left, mediaSegment))
	}
	return segments
}

func mediaTokens(record *mediaRecord, sent []float64) int {
	seconds := 0.0
	for _, s := range sent {
		seconds += s
	}
	tokens := int(math.Ceil(seconds * 10))
	if record.Tool == "watch" {
		tokens += int(math.Ceil(record.Duration/math.Max(0.5, record.Duration/32))) * 510
	}
	return tokens
}
