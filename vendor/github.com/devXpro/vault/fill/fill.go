package fill

import "time"

// Outcome is a fill's result as a receiver reports it (docs/PROTOCOL.md §9.7).
type Outcome string

// Outcomes of a fill, and of an envelope that never reached a fill.
const (
	Done               Outcome = "done"
	NeedsCode          Outcome = "needs_code"
	Rejected           Outcome = "rejected"
	WrongSite          Outcome = "wrong_site"
	NoLoginForm        Outcome = "no_login_form"
	TargetGone         Outcome = "target_gone"
	BackendUnavailable Outcome = "backend_unavailable"
	Timeout            Outcome = "timeout"
	EnvelopeInvalid    Outcome = "envelope_invalid"
	// NotAccepted: the form did not take the values (a filled field was empty again right after the fill, or the
	// submit control stayed disabled), so nothing was sent.
	NotAccepted Outcome = "not_accepted"
	// LoginRejected: a login-only step was sent and the site did not go on to a password step.
	LoginRejected Outcome = "login_rejected"
	// LoginSent: a login-only step was sent and the site moved on without asking for a password or a code.
	LoginSent Outcome = "login_sent"
	// Captcha (v1.4): a login step or a password step was sent and the site shows a challenge ("verify you are
	// human") with nothing else asked: it waits for a person. Detail login_step (no password went out) or
	// password_step. The fill's tab is handed over, as after login_sent.
	Captcha Outcome = "captcha"

	// Outcomes of a sign-up (Mode ModeSignup, PROTOCOL.md §9.6 "Sign-up mode").

	// SignedUp: the sign-up form was sent and its password fields are gone.
	SignedUp Outcome = "signed_up"
	// SignupUnclear: the sign-up form was sent (or may have been) and the page still shows it, or the watch could not
	// tell: an error, a captcha, "e-mail taken". The site may hold the password.
	SignupUnclear Outcome = "signup_unclear"
	// NoSignupForm: the tab shows no sign-up form a fill may take (no evidence of a sign-up, a current-password field,
	// three or more password fields, a password field already filled, a login form...); nothing was sent.
	NoSignupForm Outcome = "no_signup_form"
	// LoginMismatch: the sign-up form's login field holds another login than the request's; nothing was sent.
	LoginMismatch Outcome = "login_mismatch"
	// PasswordRules: the password does not fit the field's minlength, maxlength or pattern; nothing was filled.
	PasswordRules Outcome = "password_rules"
)

// Fill modes (Request.Mode).
const (
	ModeLogin  = ""       // a login, as before v1.4
	ModeSignup = "signup" // a sign-up: the new password goes into the sign-up form of the caller's own tab
)

// MaxFill is the longest a fill may take (vault waits 75 s for a report after it hands out the envelope).
const MaxFill = 45 * time.Second

// MaxPrecheck is the longest a sign-up pre-check may take: it runs before the receiver publishes its key; vaultd's
// daemon gives it 8 s, and vault waits 20 s for the key or the pre-check's report.
const MaxPrecheck = 5 * time.Second

// Fields are the values of one login. The caller owns them and wipes them after Fill returns.
type Fields struct {
	Login    []byte // may be empty for a password-only form
	Password []byte
}

// Wipe overwrites the values.
func (f *Fields) Wipe() {
	clear(f.Login)
	clear(f.Password)
	f.Login, f.Password = nil, nil
}

// Request is one fill.
type Request struct {
	// Tab is the caller's tab, the one the receiver's target names, as the Driver names it (TabSyntax).
	Tab     string
	Origins []string // allowed origins, from the opened bundle (never from vault's text)
	// URL is the record's login page when its site text names one with a path (origin.LoginURL), else "": the fill
	// then loads the caller tab's own page, which must be on Origins.
	URL      string
	Fields   Fields    // owned by the caller, wiped by the caller after Fill returns
	Deadline time.Time // at most MaxFill ahead
	// Mode is ModeLogin ("") or ModeSignup, from the envelope's context. A login never fills a sign-up form and a
	// sign-up never fills a login form. A sign-up fills in the caller's own tab and never hands a tab over (URL is not
	// used).
	Mode string
}

// Result is what a fill gives back: never a value, a URL or page text.
type Result struct {
	Outcome Outcome
	Detail  string // a short code (^[a-z_]{1,32}$) for logs and the report
	// Tab (done, needs_code, login_sent and captcha only) is the fill's own tab where the site's session now continues,
	// handed to the caller after its login tab was closed (TabSyntax); "" when there is none.
	Tab string
}

// PrecheckRequest is a sign-up's look at the caller's tab before the receiver publishes its key: no value exists yet.
type PrecheckRequest struct {
	Tab     string   // the caller's tab, as in Request
	Origins []string // allowed origins of the request's site
	// Login is the login the request will register (vault's text: the assistant's own, not a value of a bundle); the
	// sign-up form's login field must be empty or hold it. "" skips that check.
	Login string
}

// Rules are the constraints the sign-up form's password fields set, for the password's generator. Zero values mean
// none. Pattern and PasswordRules are page text: at most MaxRuleText bytes, without control characters, else "".
type Rules struct {
	MinLength     int    `json:"min_length,omitempty"`
	MaxLength     int    `json:"max_length,omitempty"`
	Pattern       string `json:"pattern,omitempty"`        // the HTML pattern attribute, as the page has it
	PasswordRules string `json:"password_rules,omitempty"` // the passwordrules attribute (Apple's syntax)
}

// MaxRuleText is the longest Pattern or PasswordRules a pre-check passes on: the receiver API's bound for them (vault
// refuses a longer one in the key op, PROTOCOL §8.6).
const MaxRuleText = 512

// PrecheckResult is a pre-check's answer: Outcome "" when the tab may go on to the phone, else the refusal that ends
// the request (wrong_site, no_signup_form, login_mismatch, target_gone, backend_unavailable, timeout...). Never a
// value, a URL or page text but the rules.
type PrecheckResult struct {
	Outcome Outcome
	Detail  string // a short code (^[a-z_]{1,32}$)
	Rules   Rules  // only when Outcome is ""
}

// OK tells whether the tab passed.
func (r PrecheckResult) OK() bool { return r.Outcome == "" }
