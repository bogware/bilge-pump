package notify

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sns"

	"github.com/bogware/bilge-pump/internal/config"
)

type fakeSNS struct {
	in  *sns.PublishInput
	err error
}

func (f *fakeSNS) Publish(_ context.Context, in *sns.PublishInput, _ ...func(*sns.Options)) (*sns.PublishOutput, error) {
	f.in = in
	return &sns.PublishOutput{}, f.err
}

func TestSNS(t *testing.T) {
	const topic = "arn:aws:sns:eu-west-1:111111111111:bilge-pump"
	n, err := New(context.Background(), config.Notifier{Name: "ops", Type: "sns", On: []string{"source-alert"}, SNS: &config.SNSNotifier{TopicARN: topic}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !n.Wants(EventSourceAlert) || n.Wants(EventSuccess) {
		t.Error("wrong subscription")
	}
	f := &fakeSNS{}
	n.(*snsTopic).client = f
	ev := Event{Type: EventSourceAlert, Severity: "warning", Policy: "nightly", Title: "bilge-pump: 2 changes — é", Summary: "Something changed.",
		Time: time.Unix(0, 0), Failures: []string{"github/github.com/example-org/repo/widgets: tag v1 was deleted"}, Facts: []Fact{{"Units", "3"}}}
	if err := n.Send(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if *f.in.TopicArn != topic || *f.in.Subject != "bilge-pump: 2 changes ? ?" {
		t.Errorf("topic %s, subject %q", *f.in.TopicArn, *f.in.Subject)
	}
	for _, want := range []string{"Something changed.", "Changes:", "tag v1 was deleted", "Units: 3"} {
		if !strings.Contains(*f.in.Message, want) {
			t.Errorf("message lacks %q:\n%s", want, *f.in.Message)
		}
	}
	if a := f.in.MessageAttributes; *a["event"].StringValue != "source-alert" || *a["policy"].StringValue != "nightly" || *a["severity"].StringValue != "warning" {
		t.Errorf("attributes = %v", a)
	}

	// A huge run stays within the limits of the API.
	ev.Title = strings.Repeat("x", 300)
	ev.Failures = nil
	for range 5000 {
		ev.Failures = append(ev.Failures, strings.Repeat("é", 2000))
	}
	if err := n.Send(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if len(*f.in.Subject) > 100 || len(*f.in.Message) > 256<<10 {
		t.Errorf("subject of %d and message of %d bytes", len(*f.in.Subject), len(*f.in.Message))
	}

	f.err = errors.New("AuthorizationError")
	if err := n.Send(context.Background(), ev); err == nil || !strings.Contains(err.Error(), "ops") {
		t.Errorf("error = %v", err)
	}
	if _, err := New(context.Background(), config.Notifier{Name: "ops", Type: "sns"}, nil); err == nil {
		t.Error("a notifier without a topic was accepted")
	}
}
