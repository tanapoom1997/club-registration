// Package apperr holds the API's error codes, their HTTP status and default messages: the one
// table of apps/api/src/errors.ts, with the codes of ERROR_CODES in packages/shared/src/error.ts.
// Services return an *Error; only the HTTP layer turns it into a response.
package apperr

import "net/http"

// Code is an error code the web app branches on. The values are the contract (ERROR_CODES).
type Code string

// The codes of ERROR_CODES in packages/shared/src/error.ts, in the same order.
const (
	BadRequest              Code = "bad_request"
	ValidationError         Code = "validation_error"
	NotFound                Code = "not_found"
	InternalError           Code = "internal_error"
	Unauthorized            Code = "unauthorized"
	Forbidden               Code = "forbidden"
	InvalidCredentials      Code = "invalid_credentials" //nolint:gosec // G101: an error code, not a credential
	InvalidCurrentPassword  Code = "invalid_current_password"
	PasswordChangeRequired  Code = "password_change_required"
	RateLimited             Code = "rate_limited"
	RoundExists             Code = "round_exists"
	RoundNotEmpty           Code = "round_not_empty"
	FileTooLarge            Code = "file_too_large"
	UnsupportedFile         Code = "unsupported_file"
	InvalidWorkbook         Code = "invalid_workbook"
	ImportFileMismatch      Code = "import_file_mismatch"
	ImportInvalid           Code = "import_invalid"
	ImportConflict          Code = "import_conflict"
	IdempotencyKeyReused    Code = "idempotency_key_reused"
	NothingToIssue          Code = "nothing_to_issue"
	CapacityBelowRegistered Code = "capacity_below_registered"
	NothingToExport         Code = "nothing_to_export"
	ExportOutdated          Code = "export_outdated"
	RoundStudentsMoved      Code = "round_students_moved"
	StudentProfileMissing   Code = "student_profile_missing"
	ClubFull                Code = "club_full"
	AlreadyRegistered       Code = "already_registered"
	RoundNotOpen            Code = "round_not_open"
	NotRegistered           Code = "not_registered"
	AlreadyInClub           Code = "already_in_club"
	WaitlistNotNeeded       Code = "waitlist_not_needed"
	ClubNotAccepting        Code = "club_not_accepting"
	NotWaitlisted           Code = "not_waitlisted"
	StudentNotInRoundGrade  Code = "student_not_in_round_grade"
	NotInQueue              Code = "not_in_queue"
	QueueRequired           Code = "queue_required"
	QueueOff                Code = "queue_off"
)

type entry struct {
	status  int
	message string
}

// table is every code's HTTP status and default message, as HTTP_STATUS and DEFAULT_MESSAGES in
// apps/api/src/errors.ts. A code missing here is a bug that TestTableCoversEveryCode catches.
var table = map[Code]entry{
	BadRequest:             {http.StatusBadRequest, "Invalid request"},
	ValidationError:        {http.StatusBadRequest, "Request failed validation"},
	InvalidCurrentPassword: {http.StatusBadRequest, "Current password is incorrect"},
	Unauthorized:           {http.StatusUnauthorized, "Authentication required"},
	InvalidCredentials:     {http.StatusUnauthorized, "Invalid login ID or password"},
	Forbidden:              {http.StatusForbidden, "Not allowed"},
	PasswordChangeRequired: {http.StatusForbidden, "Password must be changed first"},
	StudentProfileMissing: {
		http.StatusForbidden,
		"This student account has no grade or classroom yet; ask an admin to import it",
	},
	QueueRequired: {
		http.StatusForbidden,
		"Choosing a club in an open round needs your turn in the queue; join the queue and wait for it",
	},
	NotFound:    {http.StatusNotFound, "Not found"},
	RoundExists: {http.StatusConflict, "A round for this term and grade already exists"},
	RoundNotEmpty: {
		http.StatusConflict,
		"Round still has clubs, registration data or queue tickets attached",
	},
	FileTooLarge:    {http.StatusRequestEntityTooLarge, "File is larger than the import limit"},
	UnsupportedFile: {http.StatusUnsupportedMediaType, "Only .xlsx files are accepted"},
	InvalidWorkbook: {http.StatusBadRequest, "The file could not be read as an Excel workbook"},
	ImportFileMismatch: {
		http.StatusConflict,
		"The file differs from the previewed one; preview it again",
	},
	ImportInvalid: {http.StatusUnprocessableEntity, "The file has errors; nothing was imported"},
	ImportConflict: {
		http.StatusConflict,
		"Data changed while importing (e.g. registrations above the new capacity); preview again",
	},
	IdempotencyKeyReused: {
		http.StatusConflict,
		"This request was already carried out; send a new request to do it again",
	},
	NothingToIssue: {http.StatusConflict, "No student in this scope can be issued a password"},
	CapacityBelowRegistered: {
		http.StatusConflict,
		"Capacity cannot be lower than the number of students already registered",
	},
	NothingToExport: {http.StatusNotFound, "There is nothing in this round to export"},
	ExportOutdated: {
		http.StatusConflict,
		"Students of this round have moved to another grade since, so its lists can no longer be made",
	},
	RoundStudentsMoved: {
		http.StatusConflict,
		"Students of this round have moved to another grade since it closed, so it cannot be reopened",
	},
	ClubFull: {http.StatusConflict, "This club is full"},
	ClubNotAccepting: {
		http.StatusConflict,
		"This club takes no students (capacity 0), so it has no waitlist",
	},
	AlreadyRegistered: {
		http.StatusConflict,
		"You are already registered in another club this round; cancel it first",
	},
	RoundNotOpen:  {http.StatusConflict, "Registration for this round is not open"},
	NotRegistered: {http.StatusConflict, "You are not registered in a club this round"},
	AlreadyInClub: {http.StatusConflict, "You already have a seat in this club"},
	WaitlistNotNeeded: {
		http.StatusConflict,
		"This club has a free seat; take it directly instead of waiting",
	},
	NotWaitlisted:          {http.StatusConflict, "You are not on a waitlist this round"},
	StudentNotInRoundGrade: {http.StatusConflict, "The student is not in this round's grade"},
	NotInQueue: {
		http.StatusConflict,
		"You have no live queue ticket in this round; join the queue again",
	},
	QueueOff:      {http.StatusConflict, "This round has no queue; choose clubs without queueing"},
	RateLimited:   {http.StatusTooManyRequests, "Too many requests, try again later"},
	InternalError: {http.StatusInternalServerError, "Internal server error"},
}

// Error is a business error with the code and message the client receives.
type Error struct {
	Code    Code
	Message string
}

// New returns the error for code with its default message.
func New(code Code) *Error {
	return &Error{Code: code, Message: table[code].message}
}

// WithMessage returns the error for code with a message of its own, for the few places that
// explain more than the default.
func WithMessage(code Code, message string) *Error {
	return &Error{Code: code, Message: message}
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

// Status is the HTTP status the code is answered with.
func (e *Error) Status() int { return Status(e.Code) }

// Status is the HTTP status of code; an unknown code is a bug, answered as a server error.
func Status(code Code) int {
	if e, ok := table[code]; ok {
		return e.status
	}
	return http.StatusInternalServerError
}
