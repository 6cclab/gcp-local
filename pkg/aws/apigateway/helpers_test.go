package apigateway_test

import (
	"encoding/json"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
)

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

type queues struct {
	e *env
	c *awssqs.Client
}

func newSQS(e *env) *queues { return &queues{e, awssqs.NewFromConfig(e.st.Config())} }

func (q *queues) create(name string) string {
	out, err := q.c.CreateQueue(q.e.ctx(), &awssqs.CreateQueueInput{QueueName: aws.String(name)})
	q.e.must(err)
	return aws.ToString(out.QueueUrl)
}

func (q *queues) receive(url string) string {
	out, err := q.c.ReceiveMessage(q.e.ctx(), &awssqs.ReceiveMessageInput{QueueUrl: &url, MaxNumberOfMessages: 1})
	q.e.must(err)
	if len(out.Messages) == 0 {
		return ""
	}
	return aws.ToString(out.Messages[0].Body)
}
