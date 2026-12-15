package notify

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsarn "github.com/aws/aws-sdk-go-v2/aws/arn"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sns/types"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/redact"
)

// snsPublisher is the part of the SNS client in use (replaced in tests).
type snsPublisher interface {
	Publish(ctx context.Context, in *sns.PublishInput, opts ...func(*sns.Options)) (*sns.PublishOutput, error)
}

// snsTopic publishes plain-text messages to an Amazon SNS topic, which
// delivers them by email or to any other subscription.
type snsTopic struct {
	base
	cfg config.SNSNotifier

	mu     sync.Mutex
	client snsPublisher
}

// Limits of the SNS API.
const (
	snsMaxSubject = 100
	snsMaxItems   = 100
	snsMaxMessage = 200 << 10 // of 256 KiB, leaving room for attributes
)

func (s *snsTopic) publisher(ctx context.Context) (snsPublisher, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		return s.client, nil
	}
	arn, err := awsarn.Parse(s.cfg.TopicARN)
	if err != nil {
		return nil, fmt.Errorf("sns.topicArn: %w", err)
	}
	c, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(arn.Region))
	if err != nil {
		return nil, fmt.Errorf("loading AWS configuration: %w", err)
	}
	s.client = sns.NewFromConfig(c)
	return s.client, nil
}

func (s *snsTopic) Send(ctx context.Context, ev Event) error {
	c, err := s.publisher(ctx)
	if err != nil {
		return &SendError{Notifier: s.name, Err: errors.New(redact.Error(err))}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	attr := func(v string) types.MessageAttributeValue {
		return types.MessageAttributeValue{DataType: aws.String("String"), StringValue: aws.String(v)}
	}
	// Subscriptions can filter on these.
	attrs := map[string]types.MessageAttributeValue{"event": attr(ev.Type)}
	if ev.Severity != "" {
		attrs["severity"] = attr(ev.Severity)
	}
	if ev.Policy != "" {
		attrs["policy"] = attr(ev.Policy)
	}
	body := plainText(ev, snsMaxItems)
	if len(body) > snsMaxMessage {
		body = strings.ToValidUTF8(body[:snsMaxMessage], "") + "\n…\n"
	}
	in := &sns.PublishInput{TopicArn: aws.String(s.cfg.TopicARN), Subject: aws.String(snsSubject(ev.Title)), Message: aws.String(body), MessageAttributes: attrs}
	if _, err := c.Publish(ctx, in); err != nil {
		// The SDK has already retried what is worth retrying.
		return &SendError{Notifier: s.name, Err: errors.New(redact.Error(err))}
	}
	return nil
}

// snsSubject makes a title acceptable as an email subject for SNS:
// printable ASCII, at most 100 characters, starting with a letter or digit.
func snsSubject(title string) string {
	var b strings.Builder
	for _, r := range title {
		if r < ' ' || r > '~' {
			r = '?'
		}
		b.WriteRune(r)
	}
	t := strings.TrimLeft(b.String(), " -:?")
	if t == "" {
		t = "bilge-pump"
	}
	if len(t) > snsMaxSubject {
		t = t[:snsMaxSubject-3] + "..."
	}
	return t
}
