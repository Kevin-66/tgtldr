package richformat

// Not upstream: copied into tgtldr by kraken's tldr-app Dockerfile (patch 11). Guide is added to the final prompt of
// summaries, daily digests and Catch Ups. It asks for Markdown, not HTML: summaries are stored as Markdown, tldr-web
// reads the same text and would show HTML tags literally, and bot_rich.go turns this Markdown into Telegram rich HTML.
//
// SplitSourceLists is for digest delivery: the model sometimes writes [S006, S008], and upstream only turns single
// [S006] tags into chat names, so the list reached Telegram as it stood.

import (
	"regexp"
	"strings"

	"github.com/fr0der1c/tgtldr/app/internal/model"
)

var (
	sourceListPattern      = regexp.MustCompile(`\[S[0-9]{3,}(?:\s*[,，、]\s*S[0-9]{3,})+\]`)
	sourceSeparatorPattern = regexp.MustCompile(`\s*[,，、]\s*`)
)

// SplitSourceLists rewrites [S006, S008] as [S006][S008].
func SplitSourceLists(content string) string {
	return sourceListPattern.ReplaceAllStringFunc(content, func(list string) string {
		return "[" + sourceSeparatorPattern.ReplaceAllString(strings.Trim(list, "[]"), "][") + "]"
	})
}

func Guide(language model.Language) string {
	if language == model.LanguageEN {
		return `Formatting additions (Telegram and the web page render this Markdown as tables and links):
- When comparing two or more similar things on several attributes (rewards, requirements, deadlines, fees, prices, plans), use a Markdown table instead of parallel sentences: one row per thing, at most 4 columns, short phrases in the cells, no pipe characters inside a cell, and explanations and conditions below the table. Don't build a table for a single thing or a single attribute. Write the table at the left margin, outside any list: end the list first, give it a one-line lead-in, then the table.
- Every topic in a forum transcript has a "链接：" line with its URL. End each concrete finding that comes from such a topic with [原帖](URL), using the URL of the topic it came from. Do the same for any other URL given in the input. Only use URLs exactly as they appear in the input; never invent or rewrite one, and write no link when the input has none.
- Leave a blank line before and after tables.
- Don't output HTML tags or any format other than Markdown.`
	}
	return `排版补充（Telegram 和网页会把这些 Markdown 渲染成表格和链接）：
- 比较两个及以上同类对象的多项属性时（奖励、门槛、期限、费率、价格、方案差异等），用 Markdown 表格，不要写成并列长句：一行一个对象，不超过 4 列，单元格只写短语，单元格内不要出现竖线，解释和适用条件写在表格下方。不要为单个对象或只有一项属性的内容造表。表格必须顶格写在列表之外：先结束列表，用一句话引出，再写表格，不要缩进。
- 论坛记录里每个话题都有一行“链接：”。凡是来自这些话题的具体发现，在该条末尾写 [原帖](URL)，URL 用该发现所属话题的那一行。输入里给出的其他 URL 也同样处理。只用输入里原样出现的 URL，不要编造或改写；输入里没有 URL 就不写链接。
- 表格前后留空行。
- 不要输出 HTML 标签，也不要使用 Markdown 以外的格式。`
}
