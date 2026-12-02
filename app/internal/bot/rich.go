package bot

// Not upstream: copied into tgtldr's bot package by kraken's tldr-app Dockerfile (patch 10), which renames upstream's
// formatInlineTelegramHTML out of the way and adds one hook to SendLongMessage.
//
// formatInlineTelegramHTML replaces upstream's for every bot message. Upstream swapped code spans for %TGTLDR_HTML_0%
// tokens, then bold, and put them back in index order, so a code span inside **bold** left its raw token in the
// message. Its bold pattern also couldn't cross a "*", so **E*Trade …** went out with its asterisks. This one scans
// the line once instead. There are deliberately no CommonMark flanking rules: they leave **台北晶华（Regent）**房间 unbolded,
// which is what happens in tldr-web. Code is written between bold runs, not inside them, since sendMessage entities
// don't allow bold around code.
//
// sendRich sends a summary, digest or Catch Up as Telegram Rich Messages (Bot API 10.1+, sendRichMessage with HTML: a
// real title and headings, nested lists, tables, quotes). The lead section stays in full and the text under every
// later heading folds into <details>, as bot_fold.go does with blockquotes. A message too big for one rich message is
// cut between sections into several, numbered in their titles (" · 2/3"). If the lead or one section is too big by
// itself, or Telegram refuses the first part, SendLongMessage sends everything as classic messages, where
// classicMarkdown flattens what they can't show; if it refuses a later part, only that part and the rest go classic.
// TGTLDR_TELEGRAM_RICH=false skips rich messages.
//
// The size that counts is bytes of HTML, not characters of text. Telegram documents 32768 characters, but it reads
// only about the first 35,000 bytes of the HTML (34,996 in three tests on 2026-11-19: CJK text, ASCII with long
// links, and a digest), parses that and answers ok: everything after is lost without an error, mid-sentence. A CJK
// character is 3 bytes and every link carries its URL, so a digest of 29,000 characters is 87,000 bytes. Each part
// therefore stays under 32768 bytes of HTML, and Telegram's answer, the message as it kept it, is checked: a part
// that lost text is logged ("telegram kept only …").
//
// Summaries stay Markdown in the database: tldr-web and the digest merge read the same text, and tldr-web would show
// HTML tags literally. prompt_rich.go tells the model which Markdown to use. rich_message.markdown isn't used because
// it would read $400 … $1,000 as a formula.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	richMessageHTMLLimit  = 32768 // bytes of HTML per rich message, about 2,000 under where Telegram cuts
	richMessageBlockLimit = 500
	richPartNumberRoom    = len(" · 999/999") // what a part number can add to a title
)

var (
	inlineLinkPattern = regexp.MustCompile(`^\[(.*?)\]\((https?://[^\s)]+)\)`)
	mdRulePattern     = regexp.MustCompile(`^(?:-{3,}|\*{3,}|_{3,})$`)
	mdTitlePattern    = regexp.MustCompile(`^\*\*([^\n]+)\*\*(\n|$)`)
	mdTableRule       = regexp.MustCompile(`^\|?\s*:?-+:?\s*(?:\|\s*:?-+:?\s*)*\|?$`)
	richBlockPattern  = regexp.MustCompile(`<(?:p|h[1-6]|hr|pre|details|ul|ol|li|table|tr|blockquote)\b`)

	// Only what HTML needs. html.EscapeString also writes &#39; and &#34;, and the rich HTML docs don't promise that
	// numeric entities are decoded.
	telegramTextEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	telegramAttrEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
)

func formatInlineTelegramHTML(input string) string {
	return renderInline(input, "", "")
}

// renderInline renders one line of Markdown, wrapping its text and links in openTags and closeTags.
func renderInline(input, openTags, closeTags string) string {
	var out, text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			out.WriteString(openTags + telegramTextEscaper.Replace(text.String()) + closeTags)
			text.Reset()
		}
	}
	for i := 0; i < len(input); {
		rest := input[i:]
		switch {
		case rest[0] == '\\' && len(rest) > 1 && isASCIIPunctuation(rest[1]):
			text.WriteByte(rest[1])
			i += 2
			continue
		case rest[0] == '`':
			if end := strings.IndexByte(rest[1:], '`'); end > 0 {
				flush()
				out.WriteString("<code>" + telegramTextEscaper.Replace(rest[1:1+end]) + "</code>")
				i += end + 2
				continue
			}
		case rest[0] == '[':
			if link := inlineLinkPattern.FindStringSubmatch(rest); link != nil {
				flush()
				out.WriteString(openTags + `<a href="` + telegramAttrEscaper.Replace(link[2]) + `">` +
					telegramTextEscaper.Replace(link[1]) + "</a>" + closeTags)
				i += len(link[0])
				continue
			}
		case strings.HasPrefix(rest, "**"):
			if end := closingMark(rest[2:], "**"); end > 0 {
				flush()
				out.WriteString(renderInline(rest[2:2+end], openTags+"<b>", "</b>"+closeTags))
				i += end + 4
				continue
			}
		case rest[0] == '*' && opensItalic(input, i):
			if end := closingItalic(rest[1:]); end > 0 {
				flush()
				out.WriteString(renderInline(rest[1:1+end], openTags+"<i>", "</i>"+closeTags))
				i += end + 2
				continue
			}
		}
		text.WriteByte(rest[0])
		i++
	}
	flush()
	return out.String()
}

// closingMark finds mark in s, skipping backslash escapes and code spans, or returns -1.
func closingMark(s, mark string) int {
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\':
			i++
		case s[i] == '`':
			if end := strings.IndexByte(s[i+1:], '`'); end >= 0 {
				i += end + 1
			}
		case strings.HasPrefix(s[i:], mark):
			return i
		}
	}
	return -1
}

// opensItalic keeps the "*" in E*Trade and 3*5 literal: it must not follow a letter or digit.
func opensItalic(s string, at int) bool {
	if at+1 >= len(s) || s[at+1] == ' ' || s[at+1] == '*' {
		return false
	}
	return at == 0 || (s[at-1] != '*' && !isASCIIWord(s[at-1]))
}

func closingItalic(s string) int {
	for from := 0; from < len(s); {
		at := closingMark(s[from:], "*")
		if at < 0 {
			return -1
		}
		at += from
		after := at + 1
		if at > 0 && s[at-1] != ' ' && s[at-1] != '*' && (after == len(s) || (s[after] != '*' && !isASCIIWord(s[after]))) {
			return at
		}
		from = after
	}
	return -1
}

func isASCIIWord(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isASCIIPunctuation(c byte) bool {
	return c > ' ' && c < 0x7f && !isASCIIWord(c)
}

// richPart is one rich message.
type richPart struct {
	html string
	rest string // the Markdown to send as classic messages if this part fails: this part and all after it
}

// richMessages is the Markdown of a whole message as rich HTML, cut into as few messages as fit. The bold first line
// every delivery starts with (chat · date) is the title. The first message has the title and the lead section; after
// it, a heading with text under it becomes the title of a <details>, and one with nothing under it stays visible and
// goes with the section after it (各领域要点 over its ### groups), so a message never ends on it. Sections go into the
// messages in order and are never split; with several messages, every one has the title with its number, " · 1/3".
// Without a lead section nothing folds and the message is one piece. nil means a piece doesn't fit in a message
// by itself.
func richMessages(markdown string) []richPart {
	visible, blocks := splitLead(markdown)
	lead := trimRules(visible)
	title := ""
	if match := mdTitlePattern.FindStringSubmatch(lead); match != nil {
		title = match[1]
	}
	leadHTML := func(number string) string {
		return richBlocks(mdTitlePattern.ReplaceAllString(lead, "# ${1}"+number+"${2}"))
	}
	titleHTML := func(number string) string {
		if title == "" {
			return ""
		}
		return richBlocks("# " + title + number)
	}

	type section struct{ html, markdown string }
	var sections []section
	var waiting section // visible headings waiting for the next section
	for _, block := range blocks {
		body := trimRules(block.body)
		if body == "" {
			waiting.html += richBlocks(block.heading)
			waiting.markdown = joinMarkdown(waiting.markdown, block.heading)
			continue
		}
		heading := mdHeadingPattern.FindStringSubmatch(block.heading)[2]
		sections = append(sections, section{
			html:     waiting.html + "<details><summary>" + formatInlineTelegramHTML(heading) + "</summary>" + richBlocks(body) + "</details>",
			markdown: joinMarkdown(waiting.markdown, block.heading+"\n\n"+body),
		})
		waiting = section{}
	}
	if waiting.html != "" {
		sections = append(sections, waiting)
	}

	// Packed with room for the longest part number in every title.
	fits := func(html string) bool {
		return len(html)+richPartNumberRoom <= richMessageHTMLLimit &&
			len(richBlockPattern.FindAllString(html, -1)) <= richMessageBlockLimit
	}
	current := leadHTML("")
	if !fits(current) {
		return nil
	}
	groups := [][]section{nil}
	for _, next := range sections {
		if fits(current + next.html) {
			current += next.html
			groups[len(groups)-1] = append(groups[len(groups)-1], next)
			continue
		}
		current = titleHTML("") + next.html
		if !fits(current) {
			return nil
		}
		groups = append(groups, []section{next})
	}

	parts := make([]richPart, len(groups))
	for index, group := range groups {
		number := ""
		if len(groups) > 1 {
			number = fmt.Sprintf(" · %d/%d", index+1, len(groups))
		}
		var html strings.Builder
		if index == 0 {
			html.WriteString(leadHTML(number))
		} else {
			html.WriteString(titleHTML(number))
		}
		for _, next := range group {
			html.WriteString(next.html)
		}
		parts[index].html = html.String()
		if index == 0 {
			parts[index].rest = markdown
			continue
		}
		rest := ""
		if title != "" {
			rest = "**" + title + number + "**"
		}
		for _, later := range groups[index:] {
			for _, next := range later {
				rest = joinMarkdown(rest, next.markdown)
			}
		}
		parts[index].rest = rest
	}
	return parts
}

func joinMarkdown(first, second string) string {
	if first == "" {
		return second
	}
	return first + "\n\n" + second
}

// trimRules drops the --- that ends a section: the heading after it, or the end of a <details>, separates it anyway.
func trimRules(markdown string) string {
	lines := strings.Split(strings.TrimSpace(markdown), "\n")
	for len(lines) > 0 {
		last := strings.TrimSpace(lines[len(lines)-1])
		if last != "" && !mdRulePattern.MatchString(last) {
			break
		}
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

// classicMarkdown flattens for sendMessage what only rich messages can show: table rows become bullets, quotes plain
// lines, and rules, which sendMessage would print as ---, go.
func classicMarkdown(markdown string) string {
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case mdRulePattern.MatchString(trimmed), isTableRule(trimmed):
		case strings.HasPrefix(trimmed, "|"):
			out = append(out, "- "+strings.Join(tableCells(trimmed), " · "))
		case strings.HasPrefix(trimmed, ">"):
			out = append(out, strings.TrimSpace(strings.TrimPrefix(trimmed, ">")))
		default:
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func isTableRule(line string) bool {
	return strings.Contains(line, "|") && mdTableRule.MatchString(line)
}

// tableCells splits a table row at the pipes that aren't escaped or inside code.
func tableCells(row string) []string {
	row = strings.TrimPrefix(strings.TrimSpace(row), "|")
	if strings.HasSuffix(row, "|") && !strings.HasSuffix(row, `\|`) {
		row = row[:len(row)-1]
	}
	var cells []string
	start, inCode := 0, false
	for i := 0; i < len(row); i++ {
		switch row[i] {
		case '\\':
			i++
		case '`':
			inCode = !inCode
		case '|':
			if !inCode {
				cells = append(cells, strings.TrimSpace(row[start:i]))
				start = i + 1
			}
		}
	}
	return append(cells, strings.TrimSpace(row[start:]))
}

// richTable writes rows, the first of them the header.
func richTable(rows [][]string) string {
	var out strings.Builder
	out.WriteString("<table bordered striped>")
	for index, row := range rows {
		tag := "td"
		if index == 0 {
			tag = "th"
		}
		out.WriteString("<tr>")
		for _, cell := range row {
			out.WriteString("<" + tag + ">" + formatInlineTelegramHTML(cell) + "</" + tag + ">")
		}
		out.WriteString("</tr>")
	}
	out.WriteString("</table>")
	return out.String()
}

type richList struct {
	indent int
	tag    string
}

// richBlocks renders what summaries contain: headings, bullets and numbers nested by indent, rules, tables, quotes,
// code fences and paragraphs. Anything else stays a paragraph, as upstream's formatTelegramHTML leaves it a line.
func richBlocks(markdown string) string {
	var out strings.Builder
	var lists []richList // the open lists, outermost first; the last item of each is still open
	closeLists := func(deeperThan int) {
		for len(lists) > 0 && lists[len(lists)-1].indent > deeperThan {
			out.WriteString("</li></" + lists[len(lists)-1].tag + ">")
			lists = lists[:len(lists)-1]
		}
	}
	item := func(tag string, indent int, number, text string) {
		closeLists(indent)
		if n := len(lists); n > 0 && lists[n-1].indent == indent && lists[n-1].tag == tag {
			out.WriteString("</li><li>")
		} else {
			if n > 0 && lists[n-1].indent == indent {
				closeLists(indent - 1)
			}
			start := ""
			if number != "" && number != "1" {
				start = ` start="` + number + `"`
			}
			out.WriteString("<" + tag + start + "><li>")
			lists = append(lists, richList{indent, tag})
		}
		out.WriteString(formatInlineTelegramHTML(text))
	}

	var code []string
	inCode := false
	flushCode := func() {
		out.WriteString("<pre>" + telegramTextEscaper.Replace(strings.Join(code, "\n")) + "</pre>")
		code, inCode = nil, false
	}
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		raw := lines[i]
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "```") {
			if inCode {
				flushCode()
			} else {
				closeLists(-1)
				inCode = true
			}
			continue
		}
		if inCode {
			code = append(code, raw)
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " \t"))
		heading := mdHeadingPattern.FindStringSubmatch(trimmed)
		bullet := mdBulletPattern.FindStringSubmatch(trimmed)
		number := mdNumberPattern.FindStringSubmatch(trimmed)
		switch {
		case trimmed == "":
			closeLists(-1)
		case len(heading) == 3:
			closeLists(-1)
			out.WriteString(fmt.Sprintf("<h%[1]d>%[2]s</h%[1]d>", len(heading[1]), formatInlineTelegramHTML(heading[2])))
		case mdRulePattern.MatchString(trimmed):
			closeLists(-1)
			out.WriteString("<hr/>")
		case len(bullet) == 2:
			item("ul", indent, "", bullet[1])
		case len(number) == 3:
			item("ol", indent, number[1], number[2])
		case strings.Contains(trimmed, "|") && i+1 < len(lines) && isTableRule(strings.TrimSpace(lines[i+1])):
			closeLists(-1)
			rows := [][]string{tableCells(trimmed)}
			for i += 2; i < len(lines) && strings.Contains(lines[i], "|"); i++ {
				rows = append(rows, tableCells(lines[i]))
			}
			i--
			out.WriteString(richTable(rows))
		case strings.HasPrefix(trimmed, ">"):
			closeLists(-1)
			var quote []string
			for ; i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), ">"); i++ {
				quote = append(quote, formatInlineTelegramHTML(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i]), ">"))))
			}
			i--
			out.WriteString("<blockquote>" + strings.Join(quote, "<br>") + "</blockquote>")
		default:
			closeLists(-1)
			out.WriteString("<p>" + formatInlineTelegramHTML(trimmed) + "</p>")
		}
	}
	if inCode {
		flushCode()
	}
	closeLists(-1)
	return out.String()
}

// sendRich sends the message as rich messages and returns the Markdown still to be sent as classic messages: "" when
// every part went out, all of it when rich messages are off, it can't be cut to fit or the first part fails, and the
// failed part with the ones after it otherwise. Only Telegram's own answer is logged: other errors quote the request
// URL, which holds the bot token.
func (s *Service) sendRich(ctx context.Context, token, chatID, markdown string) string {
	if os.Getenv("TGTLDR_TELEGRAM_RICH") == "false" {
		return markdown
	}
	parts := richMessages(markdown)
	if parts == nil {
		return markdown
	}
	for index, part := range parts {
		answer, err := s.sendRichHTML(ctx, token, chatID, part.html)
		if err != nil {
			var refused *DeliveryError
			if errors.As(err, &refused) {
				log.Printf("telegram refused rich message %d of %d, sending classic messages: %s", index+1, len(parts), refused.Error())
			} else {
				log.Printf("telegram rich message %d of %d failed, sending classic messages", index+1, len(parts))
			}
			return part.rest
		}
		if kept, ok := richAnswerLength(answer); ok && kept*10 < telegramVisibleLength(part.html)*9 {
			log.Printf("telegram kept only %d of %d characters of rich message %d of %d (%d bytes of HTML)",
				kept, telegramVisibleLength(part.html), index+1, len(parts), len(part.html))
		}
	}
	return ""
}

// richAnswerLength counts the characters of text in Telegram's answer to sendRichMessage, which is the message as
// Telegram kept it: every "text" and "summary" (headings, paragraphs, bold, links' text, table cells, <details>
// titles), not URLs or list labels. The order of the text doesn't matter here.
func richAnswerLength(answer []byte) (int, bool) {
	var reply struct {
		Result struct {
			RichMessage any `json:"rich_message"`
		} `json:"result"`
	}
	if json.Unmarshal(answer, &reply) != nil || reply.Result.RichMessage == nil {
		return 0, false
	}
	count := 0
	var walk func(node any, isText bool)
	walk = func(node any, isText bool) {
		switch node := node.(type) {
		case string:
			if isText {
				count += utf8.RuneCountInString(node)
			}
		case []any:
			for _, item := range node {
				walk(item, isText)
			}
		case map[string]any:
			for key, value := range node {
				walk(value, key == "text" || key == "summary")
			}
		}
	}
	walk(reply.Result.RichMessage, false)
	return count, true
}

// sendRichHTML returns Telegram's answer.
func (s *Service) sendRichHTML(ctx context.Context, token, chatID, body string) ([]byte, error) {
	payload, err := json.Marshal(map[string]any{
		"chat_id":      chatID,
		"rich_message": map[string]any{"html": body},
	})
	if err != nil {
		return nil, fmt.Errorf("marshal rich message: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.apiBaseURL+"/bot"+token+"/sendRichMessage", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build rich message request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send rich message: %w", err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read rich message response: %w", err)
	}
	if resp.StatusCode >= 300 {
		return nil, &DeliveryError{StatusCode: resp.StatusCode, Description: strings.TrimSpace(string(answer))}
	}
	return answer, nil
}
