package main

import "fmt"

func init() {
	examples = append(examples, example{
		dir: "pubsub", files: []string{"main.tf"}, resources: 9,
		imports: []importCheck{{"google_pubsub_subscription.fulfilment", "projects/my-project/subscriptions/orders-fulfilment",
			[]string{`"attributes.region = \"eu\""`, "max_delivery_attempts = 10", `minimum_backoff = "10s"`}}},
		leftURL: func(base int) string { return fmt.Sprintf("http://localhost:%d/v1/projects/my-project/topics", base+2) },
		listKey: "topics",
	})
}
