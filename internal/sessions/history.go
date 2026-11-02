package sessions

// Message is one displayable turn decoded from a native record. History
// paging and rendering build on this shape.
type Message struct {
	Role string `json:"role"`
	Text string `json:"text"`
	Time string `json:"time,omitempty"`
}

// History is one page of a native conversation, decoded for the web API.
//
// Before is the byte cursor of the first record in this page: requesting the
// next page with it returns strictly older records. HasMore reports whether an
// older page exists. Warnings describe records that could not be shown without
// discarding the rest of the page.
type History struct {
	Messages []Message `json:"messages"`
	Before   int64     `json:"before"`
	HasMore  bool      `json:"hasMore"`
	Warnings []string  `json:"warnings"`
	// WarningDetails is the machine-readable companion of Warnings, using the
	// same taxonomy as the catalog scan. It is additive so existing clients
	// that only read warnings keep working.
	WarningDetails []WarningDetail `json:"warningDetails"`
}
