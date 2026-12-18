package library

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// escapeMD escapes the characters that would turn plain document text into Markdown or math:
// emphasis asterisks, backticks and dollar signs (a literal $ is written \$ everywhere).
func escapeMD(s string) string {
	if !strings.ContainsAny(s, "*`$") {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if r == '*' || r == '`' || r == '$' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func escapeCell(s string) string {
	s = strings.ReplaceAll(escapeMD(s), "|", `\|`)
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " ")), " ")
}

// mdTable renders rows as a pipe table; the first row is the header.
func mdTable(rows [][]string) string {
	cols := 0
	for _, r := range rows {
		if len(r) > cols {
			cols = len(r)
		}
	}
	if cols == 0 || len(rows) == 0 {
		return ""
	}
	line := func(r []string) string {
		cells := make([]string, cols)
		for i := range cells {
			if i < len(r) {
				cells[i] = r[i]
			}
		}
		return "| " + strings.Join(cells, " | ") + " |"
	}
	var b strings.Builder
	b.WriteString(line(rows[0]))
	b.WriteString("\n|")
	for i := 0; i < cols; i++ {
		b.WriteString(" --- |")
	}
	for _, r := range rows[1:] {
		b.WriteString("\n")
		b.WriteString(line(r))
	}
	return b.String()
}

// ---------------------------------------------------------------------------------------------
// DOCX
// ---------------------------------------------------------------------------------------------

type docxSeg struct {
	text         string
	bold, italic bool
}

// wrapEmphasis renders merged runs with **bold** / *italic*, keeping surrounding whitespace
// outside the markers (CommonMark ignores emphasis that hugs a space).
func wrapEmphasis(segs []docxSeg) string {
	// Merge neighbours with equal formatting first.
	var merged []docxSeg
	for _, s := range segs {
		if s.text == "" {
			continue
		}
		if n := len(merged); n > 0 && merged[n-1].bold == s.bold && merged[n-1].italic == s.italic {
			merged[n-1].text += s.text
			continue
		}
		merged = append(merged, s)
	}
	var b strings.Builder
	for _, s := range merged {
		text := escapeMD(s.text)
		core := strings.TrimSpace(text)
		if core == "" || (!s.bold && !s.italic) {
			b.WriteString(text)
			continue
		}
		lead := text[:strings.Index(text, core)]
		trail := text[len(lead)+len(core):]
		mark := ""
		switch {
		case s.bold && s.italic:
			mark = "***"
		case s.bold:
			mark = "**"
		default:
			mark = "*"
		}
		b.WriteString(lead + mark + core + mark + trail)
	}
	return b.String()
}

type docxNumbering struct {
	numToAbstract map[string]string
	fmts          map[string]map[string]string // abstractNumId -> ilvl -> numFmt
}

func (n *docxNumbering) ordered(numID, ilvl string) bool {
	if n == nil {
		return false
	}
	f := n.fmts[n.numToAbstract[numID]][ilvl]
	return f != "" && f != "bullet" && f != "none"
}

func parseDOCXNumbering(raw []byte) *docxNumbering {
	n := &docxNumbering{numToAbstract: map[string]string{}, fmts: map[string]map[string]string{}}
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var curAbs, curNum, curLvl string
	attr := func(el xml.StartElement, name string) string {
		for _, a := range el.Attr {
			if a.Name.Local == name {
				return a.Value
			}
		}
		return ""
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "abstractNum":
				curAbs = attr(el, "abstractNumId")
				n.fmts[curAbs] = map[string]string{}
			case "lvl":
				curLvl = attr(el, "ilvl")
			case "numFmt":
				if curAbs != "" && curNum == "" {
					n.fmts[curAbs][curLvl] = attr(el, "val")
				}
			case "num":
				curNum = attr(el, "numId")
				curAbs = ""
			case "abstractNumId":
				if curNum != "" {
					n.numToAbstract[curNum] = attr(el, "val")
				}
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "abstractNum":
				curAbs = ""
			case "num":
				curNum = ""
			}
		}
	}
	return n
}

// DOCXToMarkdown converts a .docx to Markdown: heading styles become # headings, list paragraphs
// become bullets or numbered items, bold/italic runs become emphasis and tables become pipe
// tables. The same zip-bomb limits as ExtractDOCX apply.
func DOCXToMarkdown(data []byte) (string, error) {
	zr, err := openCheckedZip(data)
	if err != nil {
		return "", err
	}
	var docFile, numFile *zip.File
	for _, f := range zr.File {
		switch strings.ToLower(filepath.ToSlash(f.Name)) {
		case "word/document.xml":
			docFile = f
		case "word/numbering.xml":
			numFile = f
		}
	}
	if docFile == nil {
		return "", errors.New("invalid docx: missing word/document.xml")
	}
	var totalRead int64
	rawXML, err := readZipEntryBounded(docFile, &totalRead)
	if err != nil {
		return "", fmt.Errorf("docx %s: %w", docFile.Name, err)
	}
	var numbering *docxNumbering
	if numFile != nil {
		if raw, err := readZipEntryBounded(numFile, &totalRead); err == nil {
			numbering = parseDOCXNumbering(raw)
		}
	}
	md, err := docxXMLToMarkdown(rawXML, numbering)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(md) == "" {
		return "", errors.New("docx contains no extractable text")
	}
	return md, nil
}

func docxXMLToMarkdown(rawXML []byte, numbering *docxNumbering) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(rawXML))

	var blocks []string
	lastWasList := false
	addBlock := func(s string, isList bool) {
		if strings.TrimSpace(s) == "" {
			return
		}
		sep := "\n\n"
		if isList && lastWasList {
			sep = "\n"
		}
		if len(blocks) == 0 {
			sep = ""
		}
		blocks = append(blocks, sep+s)
		lastWasList = isList
	}

	var (
		inPara, inText   bool
		segs             []docxSeg
		headingLevel     int
		numID, ilvl      string
		inRun            bool
		tblDepth         int
		tblRows          [][]string
		rowCells         []string
		cellParas        []string
		attrVal          = func(el xml.StartElement) string { return attrValue(el, "val") }
		isOn             = func(el xml.StartElement) bool { v := strings.ToLower(attrVal(el)); return v != "0" && v != "false" && v != "off" }
		inRPr            bool
		runBold, runIt   bool
		paraStyleHeading = func(val string) int {
			l := strings.ToLower(strings.TrimSpace(val))
			switch {
			case l == "title":
				return 1
			case l == "subtitle":
				return 2
			case strings.HasPrefix(l, "heading"):
				digits := strings.TrimLeft(strings.TrimPrefix(l, "heading"), " ")
				if n, err := strconv.Atoi(digits); err == nil && n >= 1 {
					if n > 6 {
						n = 6
					}
					return n
				}
				return 2
			}
			return 0
		}
	)
	finishPara := func() {
		text := strings.TrimSpace(wrapEmphasis(segs))
		var plain strings.Builder
		for _, s := range segs {
			plain.WriteString(s.text)
		}
		plainText := strings.TrimSpace(plain.String())
		segs = nil
		if tblDepth > 0 {
			if plainText != "" {
				cellParas = append(cellParas, plainText)
			}
			return
		}
		switch {
		case plainText == "":
		case headingLevel > 0:
			addBlock(strings.Repeat("#", headingLevel)+" "+escapeMD(strings.Join(strings.Fields(plainText), " ")), false)
		case numID != "" && numID != "0":
			lvl, _ := strconv.Atoi(ilvl)
			marker := "- "
			if numbering.ordered(numID, ilvl) {
				marker = "1. "
			}
			addBlock(strings.Repeat("  ", lvl)+marker+strings.Join(strings.Fields(text), " "), true)
		default:
			addBlock(text, false)
		}
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("parse word/document.xml: %w", err)
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "tbl":
				tblDepth++
				if tblDepth == 1 {
					tblRows = nil
				}
			case "tr":
				if tblDepth == 1 {
					rowCells = nil
				}
			case "tc":
				if tblDepth == 1 {
					cellParas = nil
				}
			case "p":
				inPara = true
				segs = nil
				headingLevel = 0
				numID, ilvl = "", "0"
			case "pStyle":
				if inPara && !inRun {
					headingLevel = paraStyleHeading(attrVal(el))
				}
			case "numId":
				if inPara && !inRun {
					numID = attrVal(el)
				}
			case "ilvl":
				if inPara && !inRun {
					ilvl = attrVal(el)
				}
			case "r":
				inRun = true
				runBold, runIt = false, false
			case "rPr":
				if inRun {
					inRPr = true
				}
			case "b":
				if inRPr {
					runBold = isOn(el)
				}
			case "i":
				if inRPr {
					runIt = isOn(el)
				}
			case "t":
				if inPara {
					inText = true
				}
			case "tab":
				if inPara && inRun {
					segs = append(segs, docxSeg{text: " ", bold: runBold, italic: runIt})
				}
			case "br":
				if inPara && inRun && !strings.EqualFold(attrValue(el, "type"), "page") {
					segs = append(segs, docxSeg{text: " ", bold: runBold, italic: runIt})
				}
			}
		case xml.CharData:
			if inPara && inText {
				segs = append(segs, docxSeg{text: string(el), bold: runBold, italic: runIt})
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "t":
				inText = false
			case "rPr":
				inRPr = false
			case "r":
				inRun = false
			case "p":
				if inPara {
					finishPara()
					inPara = false
				}
			case "tc":
				if tblDepth == 1 {
					rowCells = append(rowCells, escapeCell(strings.Join(cellParas, " ")))
				}
			case "tr":
				if tblDepth == 1 {
					tblRows = append(tblRows, rowCells)
				}
			case "tbl":
				if tblDepth == 1 {
					addBlock(mdTable(tblRows), false)
				}
				if tblDepth > 0 {
					tblDepth--
				}
			}
		}
	}
	return strings.Join(blocks, "") + "\n", nil
}

func attrValue(el xml.StartElement, name string) string {
	for _, a := range el.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// ---------------------------------------------------------------------------------------------
// PPTX
// ---------------------------------------------------------------------------------------------

// PPTXToMarkdown converts a .pptx to Markdown: one ## section per slide (titled by the slide's
// title placeholder), with bullets nested by paragraph level and tables as pipe tables.
func PPTXToMarkdown(data []byte) (string, error) {
	zr, err := openCheckedZip(data)
	if err != nil {
		return "", err
	}
	type slideEntry struct {
		num  int
		file *zip.File
	}
	var slides []slideEntry
	for _, f := range zr.File {
		m := slidePathRe.FindStringSubmatch(filepath.ToSlash(f.Name))
		if len(m) != 2 {
			continue
		}
		num, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		slides = append(slides, slideEntry{num: num, file: f})
	}
	if len(slides) == 0 {
		return "", errors.New("invalid pptx: no slides found under ppt/slides/slide*.xml")
	}
	sort.Slice(slides, func(i, j int) bool { return slides[i].num < slides[j].num })

	var totalRead int64
	var b strings.Builder
	for _, s := range slides {
		rawXML, err := readZipEntryBounded(s.file, &totalRead)
		if err != nil {
			return "", fmt.Errorf("pptx %s: %w", s.file.Name, err)
		}
		title, body, err := parsePPTXSlideMarkdown(rawXML)
		if err != nil {
			return "", fmt.Errorf("parse %s: %w", s.file.Name, err)
		}
		if title == "" && len(body) == 0 {
			continue
		}
		if title == "" {
			title = fmt.Sprintf("Slide %d", s.num)
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(SlideMarker(s.num))
		b.WriteString("\n\n## ")
		b.WriteString(title)
		b.WriteString("\n")
		for _, blk := range body {
			b.WriteString("\n")
			b.WriteString(blk)
			b.WriteString("\n")
		}
	}
	if b.Len() == 0 {
		return "", errors.New("pptx contains no extractable text")
	}
	return b.String(), nil
}

// pptxItem is one block of a slide in document order: a paragraph or a finished table.
type pptxItem struct {
	text  string
	level int
	title bool
	table string // non-empty for a table block
}

// parsePPTXSlideMarkdown returns the slide title and its body blocks (bullet runs and tables).
func parsePPTXSlideMarkdown(rawXML []byte) (string, []string, error) {
	dec := xml.NewDecoder(bytes.NewReader(rawXML))
	var (
		items          []pptxItem
		inSp, titleSp  bool
		inPara, inText bool
		paraLevel      int
		paraBuf        strings.Builder
		tblDepth       int
		tblRows        [][]string
		rowCells       []string
		cellBuf        []string
	)

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", nil, err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "sp":
				inSp, titleSp = true, false
			case "ph":
				if inSp {
					if t := attrValue(el, "type"); t == "title" || t == "ctrTitle" {
						titleSp = true
					}
				}
			case "tbl":
				tblDepth++
				if tblDepth == 1 {
					tblRows = nil
				}
			case "tr":
				if tblDepth == 1 {
					rowCells = nil
				}
			case "tc":
				if tblDepth == 1 {
					cellBuf = nil
				}
			case "p":
				inPara = true
				paraBuf.Reset()
				paraLevel = 0
			case "pPr":
				if inPara {
					if n, err := strconv.Atoi(attrValue(el, "lvl")); err == nil && n > 0 {
						paraLevel = n
					}
				}
			case "t":
				if inPara {
					inText = true
				}
			case "br":
				if inPara {
					paraBuf.WriteByte(' ')
				}
			}
		case xml.CharData:
			if inPara && inText {
				paraBuf.Write(el)
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "t":
				inText = false
			case "sp":
				inSp, titleSp = false, false
			case "p":
				if !inPara {
					break
				}
				inPara = false
				text := strings.Join(strings.Fields(paraBuf.String()), " ")
				if text == "" {
					break
				}
				if tblDepth > 0 {
					cellBuf = append(cellBuf, text)
					break
				}
				items = append(items, pptxItem{text: text, level: paraLevel, title: titleSp})
			case "tc":
				if tblDepth == 1 {
					rowCells = append(rowCells, escapeCell(strings.Join(cellBuf, " ")))
				}
			case "tr":
				if tblDepth == 1 {
					tblRows = append(tblRows, rowCells)
				}
			case "tbl":
				if tblDepth == 1 {
					if t := mdTable(tblRows); t != "" {
						items = append(items, pptxItem{table: t})
					}
				}
				if tblDepth > 0 {
					tblDepth--
				}
			}
		}
	}

	title := ""
	for _, it := range items {
		if it.title && title == "" {
			title = it.text
		}
	}
	if title == "" {
		// No title placeholder: a short first paragraph serves as the slide title.
		for idx, it := range items {
			if it.table != "" {
				continue
			}
			if len(it.text) <= 120 {
				title = it.text
				items = append(items[:idx], items[idx+1:]...)
			}
			break
		}
	}

	var out, run []string
	flushRun := func() {
		if len(run) > 0 {
			out = append(out, strings.Join(run, "\n"))
			run = nil
		}
	}
	for _, it := range items {
		switch {
		case it.table != "":
			flushRun()
			out = append(out, it.table)
		case it.title:
		default:
			run = append(run, strings.Repeat("  ", it.level)+"- "+escapeMD(it.text))
		}
	}
	flushRun()
	return escapeMD(title), out, nil
}
