package mail

import (
	"context"
	"errors"
	"time"

	"github.com/riverqueue/river"
)

// Job sends one message. Insert it in the transaction that makes the message true.
type Job struct {
	To      string `json:"to"`
	Subject string `json:"subject"`
	Text    string `json:"text"`
	// ExpiresAt is when the message stops being useful. A later attempt is dropped.
	ExpiresAt time.Time `json:"expires_at"`
}

// Kind names the job in the queue.
func (Job) Kind() string { return "mail.send" }

// InsertOpts caps the retries: they stretch over about a day.
func (Job) InsertOpts() river.InsertOpts { return river.InsertOpts{MaxAttempts: 10} }

// AddWorker registers the job in the worker process.
func AddWorker(workers *river.Workers, sender *Sender) {
	river.AddWorker(workers, &worker{sender: sender})
}

type worker struct {
	river.WorkerDefaults[Job]
	sender *Sender
}

func (w *worker) Work(ctx context.Context, job *river.Job[Job]) error {
	if time.Now().After(job.Args.ExpiresAt) {
		return river.JobCancel(errors.New("expired before it could be sent"))
	}
	return w.sender.Send(ctx, Message{To: job.Args.To, Subject: job.Args.Subject, Text: job.Args.Text})
}
