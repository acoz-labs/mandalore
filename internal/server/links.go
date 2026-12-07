package server

import (
	"encoding/json"

	"github.com/acoz-labs/mandalore/internal/api"
	"github.com/acoz-labs/mandalore/internal/memory"
	"github.com/acoz-labs/mandalore/internal/strictjson"
)

// LinkInput is memory_link's input: an add (from, to, type, note) or a
// withdrawal (withdraw, reason), never both (#392).
type LinkInput struct {
	RequestID string `json:"request_id" jsonschema:"Unique 16–128 character key, new for each change; reuse it unchanged only to retry identical input."`
	From      string `json:"from,omitempty" jsonschema:"To add a link: the record it goes from (record_id)."`
	To        string `json:"to,omitempty" jsonschema:"To add a link: the record it goes to (record_id)."`
	Type      string `json:"type,omitempty" jsonschema:"To add a link: depends-on, because, refines, contradicts or see-also."`
	Note      string `json:"note,omitempty" jsonschema:"To add a link: why it holds, one line, at most 256 bytes."`
	Withdraw  string `json:"withdraw,omitempty" jsonschema:"To withdraw a link: its link_id (get lists a record's links). Its history is kept."`
	// WithdrawJob withdraws every link one droid link job applied (#407).
	WithdrawJob string `json:"withdraw_job,omitempty" jsonschema:"To withdraw every link a droid link job applied: its job_id. Links it didn't apply are never touched; the records at their ends aren't offered to link jobs again for 30 days unless they change."`
	Reason      string `json:"reason,omitempty" jsonschema:"With withdraw or withdraw_job: why, at most 4096 bytes."`
	// Requeue (#410), with withdraw_job only.
	Requeue *bool `json:"requeue,omitempty" jsonschema:"With withdraw_job only: true offers the job's records and the records at both ends of its links to link jobs again at once, ignoring every earlier rest and failed job for them; default false."`
}

// linkDescription is memory_link's description, with each type's line.
var linkDescription = "Add a typed link between two existing records ({from, to, type, note?}), or withdraw one ({withdraw: link_id, reason?}), to record how records relate or to correct a link; memory_save adds links from a record it saves. Types (direction from → to): " +
	memory.LinkTypesText() + ". A link to a missing, withdrawn or conflicted record, a self-link, an unknown type or a duplicate of a current link is refused, and nothing is saved. " +
	api.WithdrawJobText + " Use one new request_id per change; retry an ambiguous response with identical input and the same request_id."

// link serves memory_link.
func (s *signet) link(c Client, m *memory.Service, raw []byte) api.Envelope {
	var in LinkInput
	if strictjson.Decode(raw, &in, api.MaxInputBytes) != nil {
		return api.Failure("input.invalid", "Invalid memory_link input.", false)
	}
	key, err := requestKey(c, in.RequestID)
	if err != nil {
		return api.Failure("input.invalid", err.Error(), false)
	}
	adding := in.From != "" || in.To != "" || in.Type != "" || in.Note != ""
	forms := 0
	for _, used := range []bool{adding, in.Withdraw != "", in.WithdrawJob != ""} {
		if used {
			forms++
		}
	}
	if in.WithdrawJob != "" && forms == 1 {
		r, err := m.WithdrawJobLinksIdempotent(key, in.WithdrawJob, in.Reason, in.Requeue != nil && *in.Requeue)
		if err != nil {
			return saveFailure(err)
		}
		return api.Success(JobLinksReceipt{JobLinksReceipt: r, Durable: true, Backup: s.wrote()})
	}
	if forms != 1 || (adding && in.Reason != "") || in.Requeue != nil {
		return api.Failure("input.invalid", "memory_link takes {from, to, type, note?} to add a link, {withdraw, reason?} to withdraw one, or {withdraw_job, reason?, requeue?} to withdraw a link job's links; nothing was saved.", false)
	}
	var r memory.LinkReceipt
	if adding {
		r, err = m.LinkIdempotent(key, memory.LinkAdd{From: in.From, To: in.To, Type: in.Type, Note: in.Note})
	} else {
		r, err = m.WithdrawLinkIdempotent(key, in.Withdraw, in.Reason)
	}
	if err != nil {
		return saveFailure(err)
	}
	return api.Success(LinkReceipt{LinkReceipt: r, Durable: true, Backup: s.wrote()})
}

// JobLinksReceipt is memory_link's withdraw_job result.
type JobLinksReceipt struct {
	memory.JobLinksReceipt
	Durable bool   `json:"durable"`
	Backup  string `json:"backup"`
}

// LinkReceipt is memory_link's result: the link as it now stands.
type LinkReceipt struct {
	memory.LinkReceipt
	Durable bool   `json:"durable"`
	Backup  string `json:"backup"`
}

// linkLimits states memory_save's links limits in its schema: at most 16
// links, each note at most 256 code points (bytes are checked on save).
func linkLimits(shared any) any {
	data, err := json.Marshal(shared)
	if err != nil {
		panic(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(data, &schema); err != nil {
		panic(err)
	}
	props, _ := schema["properties"].(map[string]any)
	links, _ := props["links"].(map[string]any)
	links["maxItems"] = memory.MaxLinks
	if items, ok := links["items"].(map[string]any); ok {
		if p, ok := items["properties"].(map[string]any); ok {
			if note, ok := p["note"].(map[string]any); ok {
				note["maxLength"] = memory.MaxLinkNoteBytes
			}
		}
	}
	return schema
}
