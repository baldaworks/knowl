package hybrid

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/baldaworks/knowl/pkg/knowl/app"
	"github.com/baldaworks/knowl/pkg/knowl/store/internal/projectionmeta"
	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
	"golang.org/x/text/unicode/norm"
)

// Page windows are byte spans in SemanticFields.Body. Empty spans cite semantic
// metadata. Query windows remain rune spans in normalized query text.
type sourceBlock struct{ start, end int }
type sourceSection struct {
	path     string
	heading  sourceBlock
	ancestry []sourceBlock
	blocks   []sourceBlock
}

func prepareStructuredPage(ctx context.Context, page SemanticFields, space app.EmbeddingSpace) (PreparedText, error) {
	var result PreparedText
	err := EmitPageFields(ctx, page, space, func(input string, span TextWindow) error {
		result.Inputs = append(result.Inputs, input)
		result.Windows = append(result.Windows, span)
		return nil
	})
	if err != nil {
		return PreparedText{}, err
	}
	return result, nil
}

// EmitPageFields emits model inputs in ordinal order together with source byte spans.
// A callback error stops the traversal immediately.
func EmitPageFields(ctx context.Context, page SemanticFields, space app.EmbeddingSpace, yield func(string, TextWindow) error) error {
	if ctx == nil || yield == nil {
		return failure(knowl.RetrievalInvalidInput)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if page.Format != "" && page.Format != projectionmeta.OKFFormat {
		return failure(knowl.RetrievalInvalidInput)
	}
	if (page.Format == "") != (page.OKF == nil) {
		return failure(knowl.RetrievalInvalidInput)
	}
	wikiPaths, err := NormalizeWikiPaths(page.WikiPaths)
	if err != nil {
		return err
	}
	fields := append([]string{page.Title, page.Body}, wikiPaths...)
	if page.OKF != nil {
		fields = append(fields, page.OKF.Type, page.OKF.Description)
		fields = append(fields, page.OKF.Tags...)
	} else {
		fields = append(fields, page.Tags, page.Description)
	}
	total := 0
	for _, field := range fields {
		if !utf8.ValidString(field) {
			return failure(knowl.RetrievalInvalidInput)
		}
		total += len(field)
		if total > MaxSemanticBytes {
			return failure(knowl.RetrievalInputLimit)
		}
	}
	if !utf8.ValidString(space.PassagePrefix) {
		return failure(knowl.RetrievalInvalidInput)
	}
	if len(space.PassagePrefix) > 256 {
		return failure(knowl.RetrievalInputLimit)
	}
	contextParts := append([]string{}, wikiPaths...)
	contextParts = append(contextParts, page.Title)
	if page.OKF != nil {
		contextParts = append(contextParts, page.OKF.Type, strings.Join(page.OKF.Tags, "\n"), page.OKF.Description)
	} else {
		contextParts = append(contextParts, page.Tags, page.Description)
	}
	contextText := normalizeSection(strings.Join(contextParts, "\n"))
	sections := parseSections(page.Body)
	count := 0
	emit := func(input string, window TextWindow) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if count >= MaxChunks {
			return failure(knowl.RetrievalProjectionCapacity)
		}
		count++
		return yield(input, window)
	}
	for _, section := range sections {
		if err := ctx.Err(); err != nil {
			return err
		}
		prefix := pageContext(space.PassagePrefix, page.Title, section, contextText)
		if len(section.blocks) == 0 {
			if prefix != space.PassagePrefix || section.heading.end > section.heading.start {
				if err := emit(prefix, TextWindow{Start: section.heading.start, End: section.heading.end}); err != nil {
					return err
				}
			}
			continue
		}
		var pending string
		window := TextWindow{}
		flush := func() error {
			if pending == "" {
				return nil
			}
			if err := emit(prefix+"\n"+pending, window); err != nil {
				return err
			}
			pending = ""
			return nil
		}
		for _, block := range section.blocks {
			part := block
			value := normalizeSection(page.Body[part.start:part.end])
			if value == "" {
				continue
			}
			remaining := ChunkRunes - utf8.RuneCountInString(prefix) - 1
			if remaining < 1 {
				return failure(knowl.RetrievalInputLimit)
			}
			if utf8.RuneCountInString(value) > remaining {
				if err := flush(); err != nil {
					return err
				}
				for part.start < part.end {
					sub := nextSourceBlock(page.Body, part, remaining)
					part.start = sub.end
					if err := emit(prefix+"\n"+normalizeSection(page.Body[sub.start:sub.end]), TextWindow{Start: sub.start, End: sub.end}); err != nil {
						return err
					}
				}
				continue
			}
			separator := ""
			if pending != "" {
				separator = "\n"
			}
			if utf8.RuneCountInString(pending+separator+value) > remaining {
				if err := flush(); err != nil {
					return err
				}
				separator = ""
			}
			if pending == "" {
				window.Start = part.start
			}
			pending += separator + value
			window.End = part.end
		}
		if err := flush(); err != nil {
			return err
		}
	}
	return nil
}

// Keep short context intact. For verbose pages give priority to the title
// and nearest heading, then use any remaining budget for additional metadata.
func pageContext(model, title string, section sourceSection, contextText string) string {
	const contextRunes = 96
	full := strings.TrimRight(contextText+"\n"+normalizeSection(section.path), "\n")
	budget := max(contextRunes/2, contextRunes-utf8.RuneCountInString(model))
	if utf8.RuneCountInString(full) <= budget {
		return model + full
	}
	heading := section.path
	if i := strings.LastIndex(heading, " / "); i >= 0 {
		heading = heading[i+3:]
	}
	title = normalizeSection(title)
	heading = normalizeSection(heading)
	if heading != "" && title != "" {
		title = firstRunes(title, (budget-1)/2)
	}
	parts := make([]string, 0, 3)
	for _, part := range []string{title, heading, contextText} {
		if part == "" || budget < 1 {
			continue
		}
		if len(parts) > 0 {
			budget--
		}
		part = firstRunes(part, budget)
		if part != "" {
			parts = append(parts, part)
			budget -= utf8.RuneCountInString(part)
		}
	}
	return model + strings.Join(parts, "\n")
}

func firstRunes(s string, limit int) string {
	for i := range s {
		if limit <= 0 {
			return s[:i]
		}
		limit--
	}
	return s
}

func normalizeSection(text string) string {
	return norm.NFC.String(strings.ReplaceAll(text, "\r\n", "\n"))
}

func parseSections(body string) []sourceSection {
	root := parser.New().Parse([]byte(body))
	sections := []sourceSection{{}}
	var headings []string
	var levels []int
	var headingSpans []sourceBlock
	for node := root.FirstChild(); node != nil; node = node.NextSibling() {
		start := node.Pos()
		if start < 0 || start >= len(body) {
			continue
		}
		start = strings.LastIndexByte(body[:start], '\n') + 1
		end := len(body)
		if next := node.NextSibling(); next != nil && next.Pos() > start {
			end = strings.LastIndexByte(body[:next.Pos()], '\n') + 1
		}
		if heading, ok := node.(*ast.Heading); ok {
			for len(levels) > 0 && levels[len(levels)-1] >= heading.Level {
				levels, headings = levels[:len(levels)-1], headings[:len(headings)-1]
				headingSpans = headingSpans[:len(headingSpans)-1]
			}
			lineEnd := strings.IndexByte(body[start:end], '\n')
			if lineEnd < 0 {
				lineEnd = end - start
			}
			if lineEnd > 0 && body[start+lineEnd-1] == '\r' {
				lineEnd--
			}
			name := strings.TrimSpace(strings.Trim(body[start:start+lineEnd], "# \r\t"))
			levels = append(levels, heading.Level)
			headings = append(headings, name)
			span := sourceBlock{start, start + lineEnd}
			headingSpans = append(headingSpans, span)
			sections = append(sections, sourceSection{path: strings.Join(headings, " / "), heading: span, ancestry: append([]sourceBlock(nil), headingSpans...)})
			continue
		}
		end = trimBlockEnd(body, start, end)
		if end > start {
			sections[len(sections)-1].blocks = append(sections[len(sections)-1].blocks, sourceBlock{start, end})
		}
	}
	if len(sections) > 1 && len(sections[0].blocks) == 0 {
		sections = sections[1:]
	}
	return sections
}

func trimBlockEnd(body string, start, end int) int {
	for end > start && (body[end-1] == '\n' || body[end-1] == '\r') {
		end--
	}
	return end
}

func nextSourceBlock(body string, block sourceBlock, limit int) sourceBlock {
	text := firstRunes(body[block.start:block.end], limit)
	for utf8.RuneCountInString(normalizeSection(text)) > limit {
		_, n := utf8.DecodeLastRuneInString(text)
		text = text[:len(text)-n]
	}
	if block.start+len(text) < block.end {
		if line := strings.LastIndexByte(text, '\n'); line >= 0 {
			text = text[:line+1]
		}
	}
	return sourceBlock{block.start, block.start + len(text)}
}
