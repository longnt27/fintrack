package ingestion

import (
	"errors"
	"regexp"
	"strings"
	"time"

	"fintrack/server/money"
)

const (
	TechIn      = "TECH_IN"
	TechOut     = "TECH_OUT"
	TechPayCard = "TECH_PAY_CARD"
	Card1Out    = "CARD_1_OUT"
	Card2Out    = "CARD_2_OUT"
)

type parsed struct {
	eventType, suffix, reference, purpose, peerProvider, peerSuffix string
	counterparty, description, currency, direction                  string
	amount                                                          money.Amount
	occurredAt                                                      time.Time
}

var errUnknownFormat = errors.New("unknown_format")

// These anchored templates are verified against synthetic fixtures. Add a
// separate template for each verified bank format rather than matching loose amounts.
const amountPattern = `((?:0|[1-9][0-9]*|[1-9][0-9]{0,2}(?:,[0-9]{3})+))`
const datePattern = `([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:Z|[+-][0-9]{2}:[0-9]{2}))`

var techTemplate = regexp.MustCompile(`^Techcombank TK \*\*([0-9]{4}) \| ([+-])` + amountPattern + ` (VND) \| ` + datePattern +
	` \| REF ([A-Za-z0-9-]{4,64}) \| (EXTERNAL|MOMO|INTERNAL|FUNDING|CARD_REPAYMENT)(?: (techcombank|cake|vpbank):([0-9]{4}))? \| ([^|\r\n]{1,120})(?: \| ([^|\r\n]{1,180}))?$`)
var cardTemplates = map[string]*regexp.Regexp{
	"cake":   regexp.MustCompile(`^Cake credit card \*\*([0-9]{4}): purchase ` + amountPattern + ` (VND) at ([^|\r\n]{1,120}) \| ` + datePattern + ` \| REF ([A-Za-z0-9-]{4,64})(?: \| ([^|\r\n]{1,180}))?$`),
	"vpbank": regexp.MustCompile(`^VPBank credit card \*\*([0-9]{4}) \| POS ` + amountPattern + ` (VND) \| Merchant ([^|\r\n]{1,120}) \| ` + datePattern + ` \| REF ([A-Za-z0-9-]{4,64})(?: \| ([^|\r\n]{1,180}))?$`),
}

func validProvider(provider string) bool {
	return provider == "techcombank" || cardTemplates[provider] != nil
}

func parse(provider, body string) (parsed, error) {
	var p parsed
	var rawAmount, rawTime string
	if provider == "techcombank" {
		m := techTemplate.FindStringSubmatch(strings.TrimSpace(body))
		if m == nil {
			return p, errUnknownFormat
		}
		p.suffix, p.direction, rawAmount, p.currency, rawTime, p.reference = m[1], m[2], m[3], m[4], m[5], m[6]
		p.purpose, p.peerProvider, p.peerSuffix, p.counterparty, p.description = m[7], m[8], m[9], m[10], m[11]
		p.eventType = TechOut
		if p.direction == "+" {
			p.eventType = TechIn
		}
		if p.purpose == "CARD_REPAYMENT" || p.purpose == "FUNDING" {
			p.eventType = TechPayCard
		}
	} else if pattern := cardTemplates[provider]; pattern != nil {
		m := pattern.FindStringSubmatch(strings.TrimSpace(body))
		if m == nil {
			return p, errUnknownFormat
		}
		p.suffix, rawAmount, p.currency, p.counterparty, rawTime, p.reference, p.description = m[1], m[2], m[3], m[4], m[5], m[6], m[7]
		p.direction, p.purpose, p.eventType = "-", "EXTERNAL", Card1Out
		if provider == "vpbank" {
			p.eventType = Card2Out
		}
	} else {
		return p, errUnknownFormat
	}
	var err error
	p.amount, err = money.Parse(strings.ReplaceAll(rawAmount, ",", ""))
	if err != nil || p.amount <= 0 || money.Validate(p.amount, p.currency) != nil {
		return p, errUnknownFormat
	}
	p.occurredAt, err = time.Parse(time.RFC3339, rawTime)
	if err != nil {
		return p, errUnknownFormat
	}
	p.reference = strings.ToUpper(p.reference)
	p.counterparty = strings.ToLower(strings.Join(strings.Fields(p.counterparty), " "))
	return p, nil
}
