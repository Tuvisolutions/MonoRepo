package mailer

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// BuildMIME renders an RFC 5322 message. Every header value is checked for
// CR/LF so placeholder values can never inject extra headers.
func BuildMIME(fromName, fromEmail, replyTo, toName, toEmail, subject, text, htmlBody, inReplyTo, references string, now time.Time) ([]byte, string, error) {
	for label, value := range map[string]string{
		"from name":   fromName,
		"from email":  fromEmail,
		"reply-to":    replyTo,
		"to name":     toName,
		"to email":    toEmail,
		"subject":     subject,
		"in-reply-to": inReplyTo,
		"references":  references,
	} {
		if strings.ContainsAny(value, "\r\n") {
			return nil, "", fmt.Errorf("%s must not contain line breaks", label)
		}
	}

	from, err := bareAddress(fromEmail)
	if err != nil {
		return nil, "", fmt.Errorf("from email is invalid")
	}
	to, err := bareAddress(toEmail)
	if err != nil {
		return nil, "", fmt.Errorf("recipient email is invalid")
	}
	var replyToHeader string
	if strings.TrimSpace(replyTo) != "" {
		parsed, err := mail.ParseAddress(strings.TrimSpace(replyTo))
		if err != nil {
			return nil, "", fmt.Errorf("reply-to email is invalid")
		}
		replyToHeader = parsed.String()
	}

	if strings.TrimSpace(text) == "" && strings.TrimSpace(htmlBody) != "" {
		text = HTMLToText(htmlBody)
	}
	if strings.TrimSpace(text) == "" {
		return nil, "", errors.New("message body is required")
	}

	domain := "localhost"
	if at := strings.LastIndex(from, "@"); at >= 0 && at < len(from)-1 {
		domain = from[at+1:]
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return nil, "", fmt.Errorf("generate message id: %w", err)
	}
	messageID := "<" + hex.EncodeToString(random) + "@" + domain + ">"

	var header bytes.Buffer
	writeHeader := func(name, value string) {
		header.WriteString(name)
		header.WriteString(": ")
		header.WriteString(value)
		header.WriteString("\r\n")
	}
	writeHeader("From", (&mail.Address{Name: strings.TrimSpace(fromName), Address: from}).String())
	writeHeader("To", (&mail.Address{Name: strings.TrimSpace(toName), Address: to}).String())
	if replyToHeader != "" {
		writeHeader("Reply-To", replyToHeader)
	}
	writeHeader("Subject", encodeHeaderText(strings.TrimSpace(subject)))
	writeHeader("Date", now.Format(time.RFC1123Z))
	writeHeader("Message-ID", messageID)
	if v := strings.TrimSpace(inReplyTo); v != "" {
		writeHeader("In-Reply-To", v)
	}
	if v := strings.TrimSpace(references); v != "" {
		writeHeader("References", v)
	}
	writeHeader("MIME-Version", "1.0")

	var body bytes.Buffer
	if strings.TrimSpace(htmlBody) == "" {
		writeHeader("Content-Type", "text/plain; charset=UTF-8")
		writeHeader("Content-Transfer-Encoding", "quoted-printable")
		if err := writeQP(&body, text); err != nil {
			return nil, "", err
		}
	} else {
		parts := multipart.NewWriter(&body)
		writeHeader("Content-Type", "multipart/alternative; boundary="+parts.Boundary())
		for _, part := range []struct {
			contentType string
			content     string
		}{
			{"text/plain; charset=UTF-8", text},
			{"text/html; charset=UTF-8", htmlBody},
		} {
			w, err := parts.CreatePart(textproto.MIMEHeader{
				"Content-Type":              {part.contentType},
				"Content-Transfer-Encoding": {"quoted-printable"},
			})
			if err != nil {
				return nil, "", fmt.Errorf("build message part: %w", err)
			}
			if err := writeQP(w, part.content); err != nil {
				return nil, "", err
			}
		}
		if err := parts.Close(); err != nil {
			return nil, "", fmt.Errorf("close message parts: %w", err)
		}
	}

	var out bytes.Buffer
	out.Write(header.Bytes())
	out.WriteString("\r\n")
	out.Write(body.Bytes())
	return out.Bytes(), messageID, nil
}

func writeQP(w interface{ Write([]byte) (int, error) }, content string) error {
	qp := quotedprintable.NewWriter(w)
	if _, err := qp.Write([]byte(content)); err != nil {
		return fmt.Errorf("encode message body: %w", err)
	}
	if err := qp.Close(); err != nil {
		return fmt.Errorf("encode message body: %w", err)
	}
	return nil
}

func bareAddress(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("address is required")
	}
	parsed, err := mail.ParseAddress(value)
	if err != nil {
		return "", err
	}
	return parsed.Address, nil
}

func encodeHeaderText(value string) string {
	for i := 0; i < len(value); i++ {
		if value[i] >= utf8.RuneSelf {
			return mime.QEncoding.Encode("UTF-8", value)
		}
	}
	return value
}

var (
	htmlDropBlocks = regexp.MustCompile(`(?is)<(script|style|head|title)[^>]*>.*?</(script|style|head|title)\s*>`)
	htmlComments   = regexp.MustCompile(`(?s)<!--.*?-->`)
	htmlBreaks     = regexp.MustCompile(`(?i)<br\s*/?>`)
	htmlBlockEnds  = regexp.MustCompile(`(?i)</(p|div|tr|h[1-6]|blockquote|table|ul|ol)\s*>`)
	htmlListItems  = regexp.MustCompile(`(?i)<li[^>]*>`)
	htmlTags       = regexp.MustCompile(`(?s)<[^>]*>`)
	spaceRuns      = regexp.MustCompile(`[ \t\f\v\x{00a0}]+`)
	blankRuns      = regexp.MustCompile(`\n{3,}`)
)

// HTMLToText derives a readable plain-text version of an HTML body.
func HTMLToText(value string) string {
	value = htmlComments.ReplaceAllString(value, "")
	value = htmlDropBlocks.ReplaceAllString(value, "")
	value = htmlBreaks.ReplaceAllString(value, "\n")
	value = htmlListItems.ReplaceAllString(value, "\n- ")
	value = htmlBlockEnds.ReplaceAllString(value, "\n")
	value = htmlTags.ReplaceAllString(value, "")
	value = html.UnescapeString(value)
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	lines := strings.Split(value, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(spaceRuns.ReplaceAllString(line, " "))
	}
	value = strings.Join(lines, "\n")
	value = blankRuns.ReplaceAllString(value, "\n\n")
	return strings.TrimSpace(value)
}

// decodeHeader decodes RFC 2047 encoded-words, returning the raw value when
// decoding is not possible.
func decodeHeader(value string) string {
	value = strings.TrimSpace(value)
	if !strings.Contains(value, "=?") {
		return value
	}
	decoded, err := (&mime.WordDecoder{}).DecodeHeader(value)
	if err != nil {
		return value
	}
	return decoded
}

// parseFrom splits a From-style header into a display name and lowercase
// address, tolerating malformed input.
func parseFrom(value string) (string, string) {
	value = strings.TrimSpace(html.UnescapeString(value))
	if value == "" {
		return "", ""
	}
	if parsed, err := mail.ParseAddress(value); err == nil {
		return strings.TrimSpace(parsed.Name), strings.ToLower(parsed.Address)
	}
	if list, err := mail.ParseAddressList(value); err == nil && len(list) > 0 {
		return strings.TrimSpace(list[0].Name), strings.ToLower(list[0].Address)
	}
	if open := strings.LastIndex(value, "<"); open >= 0 {
		if end := strings.Index(value[open:], ">"); end > 0 {
			addr := strings.TrimSpace(value[open+1 : open+end])
			name := strings.Trim(strings.TrimSpace(value[:open]), `"`)
			return decodeHeader(name), strings.ToLower(addr)
		}
	}
	if strings.Contains(value, "@") && !strings.ContainsAny(value, " \t") {
		return "", strings.ToLower(value)
	}
	return decodeHeader(value), ""
}

// firstAddress returns the first parseable address of an address-list header.
func firstAddress(value string) string {
	value = strings.TrimSpace(html.UnescapeString(value))
	if value == "" {
		return ""
	}
	if list, err := mail.ParseAddressList(value); err == nil && len(list) > 0 {
		return strings.ToLower(list[0].Address)
	}
	_, addr := parseFrom(value)
	return addr
}

var replyPrefix = regexp.MustCompile(`(?i)^\s*re\s*:`)

func replySubject(subject string) string {
	subject = strings.TrimSpace(subject)
	if replyPrefix.MatchString(subject) {
		return subject
	}
	if subject == "" {
		return "Re:"
	}
	return "Re: " + subject
}

// latin1ToUTF8 converts ISO-8859-1 bytes to UTF-8; used only when a body is
// not valid UTF-8.
func latin1ToUTF8(b []byte) string {
	runes := make([]rune, len(b))
	for i, c := range b {
		runes[i] = rune(c)
	}
	return string(runes)
}

func bodyText(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	return latin1ToUTF8(b)
}
