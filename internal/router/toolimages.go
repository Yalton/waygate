package router

import (
	"fmt"

	"github.com/maximhq/bifrost/core/schemas"
)

// hoistToolResultImages moves each image a tool returned out of its tool
// message and into a user message placed right after that run of tool
// messages. Bifrost sends tool messages to OpenAI-type providers as text
// only and puts a "[image/jpeg, ... not shown]" placeholder where each image
// was, so a model behind Waygate never saw a tool's image (waygate-9yt).
// Every provider reads images in a user message. Each image's place in its
// tool message is kept as a short note that points to the image.
//
// The rewrite depends only on each tool message itself (images are numbered
// within their own tool result), so a client that resends the same history
// gets the same bytes, and a model server's prefix cache keeps working.
//
// Requests whose tool messages carry no image are returned unchanged.
func hoistToolResultImages(messages []schemas.ChatMessage) []schemas.ChatMessage {
	if !anyToolImage(messages) {
		return messages
	}
	out := make([]schemas.ChatMessage, 0, len(messages)+1)
	var pending []schemas.ChatContentBlock // the user message for the current run of tool messages
	flush := func() {
		if len(pending) > 0 {
			out = append(out, schemas.ChatMessage{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentBlocks: pending},
			})
			pending = nil
		}
	}
	for _, msg := range messages {
		if msg.Role != schemas.ChatMessageRoleTool {
			flush()
			out = append(out, msg)
			continue
		}
		if msg.Content == nil || len(msg.Content.ContentBlocks) == 0 {
			out = append(out, msg)
			continue
		}
		callID := ""
		if msg.ChatToolMessage != nil && msg.ChatToolMessage.ToolCallID != nil {
			callID = *msg.ChatToolMessage.ToolCallID
		}
		blocks := make([]schemas.ChatContentBlock, 0, len(msg.Content.ContentBlocks))
		n := 0
		for _, block := range msg.Content.ContentBlocks {
			if !schemas.IsImageBlock(block) {
				blocks = append(blocks, block)
				continue
			}
			n++
			note := fmt.Sprintf("[image %d of this result: shown in the next message]", n)
			blocks = append(blocks, schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeText, Text: &note})
			label := fmt.Sprintf("Image %d, returned by the tool call %s:", n, callID)
			if callID == "" {
				label = fmt.Sprintf("Image %d, returned by a tool:", n)
			}
			pending = append(pending,
				schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeText, Text: &label},
				schemas.ChatContentBlock{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: block.ImageURLStruct},
			)
		}
		msg.Content = &schemas.ChatMessageContent{ContentBlocks: blocks}
		out = append(out, msg)
	}
	flush()
	return out
}

func anyToolImage(messages []schemas.ChatMessage) bool {
	for _, msg := range messages {
		if msg.Role != schemas.ChatMessageRoleTool || msg.Content == nil {
			continue
		}
		for _, block := range msg.Content.ContentBlocks {
			if schemas.IsImageBlock(block) {
				return true
			}
		}
	}
	return false
}
