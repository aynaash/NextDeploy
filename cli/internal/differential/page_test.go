//go:build differential

package differential

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/textproto"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

var (
	errNoForm = errors.New("form not found on page")

	flightPushRE  = regexp.MustCompile(`self\.__next_f\.push\(\[1,("(?:[^"\\]|\\.)*")\]\)`)
	flightRowIDRE = regexp.MustCompile(`^[0-9a-f]+:`)
	flightRefRE   = regexp.MustCompile(`"\$([A-Z@]?)[0-9a-f]+"`)
)

// htmlForm is one <form> of a page, with its fields in document order.
type htmlForm struct {
	Fields []formField
}

type formField struct {
	Name  string
	Value string
	Type  string
}

func (f *htmlForm) has(name, value string) bool {
	return slices.ContainsFunc(f.Fields, func(field formField) bool {
		return field.Name == name && (value == "" || field.Value == value)
	})
}

// forms parses every form on a page.
func forms(page []byte) []htmlForm {
	doc, err := html.Parse(bytes.NewReader(page))
	if err != nil {
		return nil
	}

	var (
		out  []htmlForm
		walk func(node *html.Node, form int)
	)

	walk = func(node *html.Node, form int) {
		if node.Type == html.ElementNode {
			switch node.Data {
			case "form":
				out = append(out, htmlForm{Fields: nil})
				form = len(out) - 1
			case "input", "textarea", "button":
				field := formField{Name: attr(node, "name"), Value: attr(node, "value"), Type: attr(node, "type")}
				if form >= 0 && field.Name != "" {
					out[form].Fields = append(out[form].Fields, field)
				}
			default:
			}
		}

		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child, form)
		}
	}

	walk(doc, -1)

	return out
}

func attr(node *html.Node, name string) string {
	for _, a := range node.Attr {
		if a.Key == name {
			return a.Val
		}
	}

	return ""
}

func findForm(page []byte, match func(*htmlForm) bool) (*htmlForm, error) {
	all := forms(page)
	for i := range all {
		if match(&all[i]) {
			return &all[i], nil
		}
	}

	return nil, errNoForm
}

// formFile is a file part of a multipart form.
type formFile struct {
	Field       string
	Name        string
	ContentType string
	Data        []byte
}

// multipartForm encodes what a browser without JavaScript submits for form:
// its hidden fields (the server action id and bound state), then values,
// then an optional file.
func multipartForm(form *htmlForm, values map[string]string, file *formFile) (body []byte, contentType string, err error) {
	var buf bytes.Buffer

	writer := multipart.NewWriter(&buf)

	for _, field := range form.Fields {
		if _, overridden := values[field.Name]; field.Type != "hidden" || overridden {
			continue
		}

		err = writer.WriteField(field.Name, field.Value)
		if err != nil {
			return nil, "", fmt.Errorf("write field %s: %w", field.Name, err)
		}
	}

	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		err = writer.WriteField(name, values[name])
		if err != nil {
			return nil, "", fmt.Errorf("write field %s: %w", name, err)
		}
	}

	if file != nil {
		err = writeFilePart(writer, file)
		if err != nil {
			return nil, "", err
		}
	}

	err = writer.Close()
	if err != nil {
		return nil, "", fmt.Errorf("close multipart: %w", err)
	}

	return buf.Bytes(), writer.FormDataContentType(), nil
}

func writeFilePart(writer *multipart.Writer, file *formFile) error {
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, file.Field, file.Name))
	header.Set("Content-Type", file.ContentType)

	part, err := writer.CreatePart(header)
	if err != nil {
		return fmt.Errorf("create file part: %w", err)
	}

	_, err = part.Write(file.Data)
	if err != nil {
		return fmt.Errorf("write file part: %w", err)
	}

	return nil
}

// canonicalBody turns an HTML page or an RSC response into its React Flight
// rows, one per line, sorted. That is the server's render result without
// what depends on timing alone: how the stream was cut into chunks, where in
// the HTML React flushed each Suspense boundary, and the row ids, which
// number rows in the order their async work finished. Row ids and the
// references to them ("$L2d", "$3") become "#" and "$L#", "$#". Other bodies
// are compared as they are (after normaliseBody).
func canonicalBody(body, contentType string) string {
	lower := strings.ToLower(contentType)

	var flight string

	switch {
	case strings.Contains(lower, "text/x-component"):
		flight = body
	case strings.Contains(lower, "text/html"):
		flight = htmlFlight(body)
		if flight == "" {
			return body
		}
	default:
		return body
	}

	rows := flightRows(flight)
	for i, row := range rows {
		rows[i] = flightRefRE.ReplaceAllString(flightRowIDRE.ReplaceAllString(row, "#:"), `"$$${1}#"`)
	}

	slices.Sort(rows)

	return strings.Join(rows, "\n")
}

// htmlFlight concatenates the Flight chunks a page inlines as
// self.__next_f.push([1, "..."]).
func htmlFlight(page string) string {
	var flight strings.Builder

	for _, match := range flightPushRE.FindAllStringSubmatch(page, -1) {
		var chunk string

		if json.Unmarshal([]byte(match[1]), &chunk) == nil {
			flight.WriteString(chunk)
		}
	}

	return flight.String()
}

// flightRows splits a Flight stream into rows, "<hex id>:<payload>\n". A
// text row, "<id>:T<hex byte length>,<bytes>", may itself hold newlines;
// they are escaped so every row is one line.
func flightRows(flight string) []string {
	var rows []string

	for flight != "" {
		colon := strings.IndexByte(flight, ':')
		if colon < 0 {
			return append(rows, flight)
		}

		if end, ok := textRowEnd(flight, colon); ok {
			rows = append(rows, strings.ReplaceAll(flight[:end], "\n", `\n`))
			flight = flight[end:]

			continue
		}

		newline := strings.IndexByte(flight, '\n')
		if newline < 0 {
			return append(rows, flight)
		}

		rows = append(rows, flight[:newline])
		flight = flight[newline+1:]
	}

	return rows
}

// textRowEnd returns where the text row starting at flight ends, if the row
// whose id ends at colon is one.
func textRowEnd(flight string, colon int) (int, bool) {
	rest := flight[colon+1:]
	if !strings.HasPrefix(rest, "T") {
		return 0, false
	}

	comma := strings.IndexByte(rest, ',')
	if comma < 1 {
		return 0, false
	}

	size, err := strconv.ParseInt(rest[1:comma], 16, 64)
	if err != nil || int(size) > len(rest)-comma-1 {
		return 0, false
	}

	return colon + 1 + comma + 1 + int(size), true
}
