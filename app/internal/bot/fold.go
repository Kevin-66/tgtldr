package bot

// Not upstream: copied into tgtldr's bot package by kraken's tldr-app Dockerfile (patch 6), used by one hook in
// SendLongMessage. A bot message shows its title and its lead section in full (今日主要结论 in a chat summary, 今日重点
// in the daily digest, 这段时间最值得关注 in a Catch Up, or their English headings). After it, every heading stays
// visible (【分话题总结】, each topic, 【零散但值得注意的信息】) and the text under each heading is folded into a Telegram
// expandable blockquote, which shows its first lines and opens with a tap. Headings and their folded text are packed
// into as few messages as fit; text too long for one message is split at paragraph breaks, one complete blockquote
// per message. Messages without such a lead section are sent as before.

import "strings"

var leadHeadings = map[string]bool{
	"今日主要结论":             true,
	"Key Takeaways":      true,
	"今日重点":               true,
	"Today's Highlights": true,
	"这段时间最值得关注":          true,
	"What Matters Most":  true,
}

type foldedBlock struct {
	heading string // the heading line, Markdown
	body    string // the text under it up to the next heading, Markdown
}

// splitLead cuts the Markdown at the first heading after the lead section (a heading of the lead's level or higher;
// sub-headings stay in the lead), and cuts the rest into headings with the text under each.
func splitLead(markdown string) (visible string, blocks []foldedBlock) {
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	leadLevel, cut, inCode := 0, -1, false
	var current *foldedBlock
	var body []string
	finish := func() {
		if current != nil {
			current.body = strings.TrimSpace(strings.Join(body, "\n"))
			blocks = append(blocks, *current)
		}
		body = body[:0]
	}
	for index, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inCode = !inCode
		}
		groups := mdHeadingPattern.FindStringSubmatch(trimmed)
		isHeading := !inCode && len(groups) == 3
		switch {
		case cut < 0 && isHeading && leadLevel == 0:
			if leadHeadings[strings.Trim(groups[2], " *：:")] {
				leadLevel = len(groups[1])
			}
		case cut < 0 && isHeading && leadLevel > 0 && len(groups[1]) <= leadLevel:
			cut = index
			current = &foldedBlock{heading: trimmed}
		case cut >= 0 && isHeading:
			finish()
			current = &foldedBlock{heading: trimmed}
		case cut >= 0:
			body = append(body, line)
		}
	}
	if cut < 0 {
		return markdown, nil
	}
	finish()
	return strings.TrimSpace(strings.Join(lines[:cut], "\n")), blocks
}

// formatTelegramMessagesFolded is formatTelegramMessages with the text after the lead section folded under its
// headings.
func formatTelegramMessagesFolded(markdown string) []string {
	markdown = classicMarkdown(markdown)
	visible, blocks := splitLead(markdown)
	if len(blocks) == 0 {
		return formatTelegramMessages(markdown)
	}
	messages := formatTelegramMessages(visible)
	add := func(html string) {
		last := len(messages) - 1
		if last >= 0 && telegramVisibleLength(messages[last])+2+telegramVisibleLength(html) <= telegramMessageVisibleLimit {
			messages[last] += "\n\n" + html
			return
		}
		messages = append(messages, html)
	}
	for _, block := range blocks {
		heading := formatTelegramHTML(block.heading)
		if block.body == "" {
			add(heading)
			continue
		}
		parts := formatTelegramMessages(block.body)
		for index, part := range parts {
			quote := "<blockquote expandable>" + part + "</blockquote>"
			if index == 0 && telegramVisibleLength(heading)+1+telegramVisibleLength(part) <= telegramMessageVisibleLimit {
				add(heading + "\n" + quote)
				continue
			}
			if index == 0 {
				add(heading)
			}
			add(quote)
		}
	}
	return messages
}
