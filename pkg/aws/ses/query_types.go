package ses

import "github.com/6cclab/stackyard/pkg/aws/protocol"

type VerifyEmailIdentityRequest struct {
	EmailAddress string
}

type VerifyEmailIdentityResponse struct{}

type VerifyEmailAddressRequest struct {
	EmailAddress string
}

type VerifyDomainIdentityRequest struct {
	Domain string
}

type VerifyDomainIdentityResponse struct {
	VerificationToken string `json:",omitempty"`
}

type VerifyDomainDkimRequest struct {
	Domain string
}

type VerifyDomainDkimResponse struct {
	DkimTokens []string
}

type ListIdentitiesRequest struct {
	IdentityType string
	NextToken    string `json:",omitempty"`
	MaxItems     int
}

type ListIdentitiesResponse struct {
	Identities []string
	NextToken  string `json:",omitempty"`
}

type GetIdentityVerificationAttributesRequest struct {
	Identities []string
}

type GetIdentityVerificationAttributesResponse struct {
	VerificationAttributes map[string]IdentityVerificationAttributes
}

type IdentityVerificationAttributes struct {
	VerificationStatus string
	VerificationToken  string `json:",omitempty"`
}

type GetIdentityDkimAttributesRequest struct {
	Identities []string
}

type GetIdentityDkimAttributesResponse struct {
	DkimAttributes map[string]IdentityDkimAttributes
}

type IdentityDkimAttributes struct {
	DkimEnabled            bool
	DkimVerificationStatus string
	DkimTokens             []string
}

type DeleteIdentityRequest struct {
	Identity string
}

type DeleteIdentityResponse struct{}

type SetIdentityNotificationTopicRequest struct {
	Identity         string
	NotificationType string
	SnsTopic         string
}

type SetIdentityNotificationTopicResponse struct{}

type SetIdentityHeadersInNotificationsEnabledRequest struct {
	Identity         string
	NotificationType string
	Enabled          bool
}

type SetIdentityHeadersInNotificationsEnabledResponse struct{}

type SetIdentityFeedbackForwardingEnabledRequest struct {
	Identity          string
	ForwardingEnabled bool
}

type SetIdentityFeedbackForwardingEnabledResponse struct{}

type GetIdentityNotificationAttributesRequest struct {
	Identities []string
}

type GetIdentityNotificationAttributesResponse struct {
	NotificationAttributes map[string]IdentityNotificationAttributes
}

type IdentityNotificationAttributes struct {
	BounceTopic                            string
	ComplaintTopic                         string
	DeliveryTopic                          string
	ForwardingEnabled                      bool
	HeadersInBounceNotificationsEnabled    bool
	HeadersInComplaintNotificationsEnabled bool
	HeadersInDeliveryNotificationsEnabled  bool
}

type SetIdentityMailFromDomainRequest struct {
	Identity            string
	MailFromDomain      string
	BehaviorOnMXFailure string
}

type SetIdentityMailFromDomainResponse struct{}

type GetIdentityMailFromDomainAttributesRequest struct {
	Identities []string
}

type GetIdentityMailFromDomainAttributesResponse struct {
	MailFromDomainAttributes map[string]IdentityMailFromDomainAttributes
}

type IdentityMailFromDomainAttributes struct {
	MailFromDomain       string
	MailFromDomainStatus string
	BehaviorOnMXFailure  string
}

type SendEmailRequest struct {
	Source               string
	Destination          Destination
	Message              Message
	ReplyToAddresses     []string
	ReturnPath           string
	SourceArn            string
	ReturnPathArn        string
	Tags                 []MessageTag
	ConfigurationSetName string
}

type Destination struct {
	ToAddresses  []string
	CcAddresses  []string
	BccAddresses []string
}

type Message struct {
	Subject Content
	Body    Body
}

type Content struct {
	Data    string
	Charset string
}

type Body struct {
	Text Content
	Html Content
}

type MessageTag struct {
	Name  string
	Value string
}

type SendEmailResponse struct {
	MessageId string
}

type SendRawEmailRequest struct {
	Source               string
	Destinations         []string
	RawMessage           RawMessage
	FromArn              string
	SourceArn            string
	ReturnPathArn        string
	Tags                 []MessageTag
	ConfigurationSetName string
}

type RawMessage struct {
	Data []byte
}

type SendRawEmailResponse struct {
	MessageId string
}

type SendTemplatedEmailRequest struct {
	Source               string
	Destination          Destination
	ReplyToAddresses     []string
	ReturnPath           string
	SourceArn            string
	ReturnPathArn        string
	Tags                 []MessageTag
	ConfigurationSetName string
	Template             string
	TemplateArn          string
	TemplateData         string
}

type SendTemplatedEmailResponse struct {
	MessageId string
}

type SendBulkTemplatedEmailRequest struct {
	Source               string
	SourceArn            string
	ReplyToAddresses     []string
	ReturnPath           string
	ReturnPathArn        string
	ConfigurationSetName string
	DefaultTags          []MessageTag
	Template             string
	TemplateArn          string
	DefaultTemplateData  string
	Destinations         []BulkEmailDestination
}

type BulkEmailDestination struct {
	Destination             Destination
	ReplacementTags         []MessageTag
	ReplacementTemplateData string
}

type SendBulkTemplatedEmailResponse struct {
	Status []BulkEmailDestinationStatus
}

type BulkEmailDestinationStatus struct {
	Status    string
	Error     string
	MessageId string
}

type CreateTemplateRequest struct {
	Template Template
}

type Template struct {
	TemplateName string
	SubjectPart  string
	TextPart     string
	HtmlPart     string
}

type CreateTemplateResponse struct{}

type GetTemplateRequest struct {
	TemplateName string
}

type GetTemplateResponse struct {
	Template Template
}

type UpdateTemplateRequest struct {
	Template Template
}

type UpdateTemplateResponse struct{}

type DeleteTemplateRequest struct {
	TemplateName string
}

type DeleteTemplateResponse struct{}

type ListTemplatesRequest struct {
	NextToken string `json:",omitempty"`
	MaxItems  int
}

type ListTemplatesResponse struct {
	TemplatesMetadata []TemplateMetadata
	NextToken         string `json:",omitempty"`
}

type TemplateMetadata struct {
	Name             string
	CreatedTimestamp protocol.Time
}

type TestRenderTemplateRequest struct {
	TemplateName string
	TemplateData string
}

type TestRenderTemplateResponse struct {
	RenderedTemplate string
}

type GetSendQuotaResponse struct {
	Max24HourSend   float64
	MaxSendRate     float64
	SentLast24Hours float64
}

type GetSendStatisticsResponse struct {
	SendDataPoints []SendDataPoint
}

type SendDataPoint struct {
	Timestamp        protocol.Time
	DeliveryAttempts int64
	Bounces          int64
	Complaints       int64
	Rejects          int64
}

type CreateConfigurationSetRequest struct {
	ConfigurationSet ConfigurationSet
}

type ConfigurationSet struct {
	Name string
}

type CreateConfigurationSetResponse struct{}

type DescribeConfigurationSetRequest struct {
	ConfigurationSetName           string
	ConfigurationSetAttributeNames []string
}

type DescribeConfigurationSetResponse struct {
	ConfigurationSet  ConfigurationSet
	EventDestinations []EventDestination
	TrackingOptions   *TrackingOptions // nil (left out) when never set, as SES does
	DeliveryOptions   *DeliveryOptions
	ReputationOptions ReputationOptions
}

type EventDestination struct {
	Name                       string
	Enabled                    bool
	MatchingEventTypes         []string
	KinesisFirehoseDestination KinesisFirehoseDestination   `json:",omitempty"`
	CloudWatchDestination      CloudWatchDestination        `json:",omitempty"`
	SNSDestination             SNSDestination               `json:",omitempty"`
	EventBridgeDestination     struct{ EventBusArn string } `json:",omitempty"`
}

type KinesisFirehoseDestination struct {
	IAMRoleARN        string
	DeliveryStreamARN string
}

type CloudWatchDestination struct {
	DimensionConfigurations []CloudWatchDimensionConfiguration
}

type CloudWatchDimensionConfiguration struct {
	DimensionName         string
	DimensionValueSource  string
	DefaultDimensionValue string
}

type SNSDestination struct {
	TopicARN string
}

type TrackingOptions struct {
	CustomRedirectDomain string
}

type DeliveryOptions struct {
	TlsPolicy string
}

type ReputationOptions struct {
	SendingEnabled           *bool
	ReputationMetricsEnabled *bool
	LastFreshStart           protocol.Time `json:",omitempty"`
}

type ListConfigurationSetsRequest struct {
	NextToken string `json:",omitempty"`
	MaxItems  int
}

type ListConfigurationSetsResponse struct {
	ConfigurationSets []ConfigurationSet
	NextToken         string `json:",omitempty"`
}

type DeleteConfigurationSetRequest struct {
	ConfigurationSetName string
}

type DeleteConfigurationSetResponse struct{}

type CreateConfigurationSetEventDestinationRequest struct {
	ConfigurationSetName string
	EventDestination     EventDestination
}

type CreateConfigurationSetEventDestinationResponse struct{}

type UpdateConfigurationSetEventDestinationRequest struct {
	ConfigurationSetName string
	EventDestination     EventDestination
}

type UpdateConfigurationSetEventDestinationResponse struct{}

type DeleteConfigurationSetEventDestinationRequest struct {
	ConfigurationSetName string
	EventDestinationName string
}

type DeleteConfigurationSetEventDestinationResponse struct{}

type CreateReceiptRuleSetRequest struct {
	RuleSetName string
}

type CreateReceiptRuleSetResponse struct{}

type DeleteReceiptRuleSetRequest struct {
	RuleSetName string
}

type DeleteReceiptRuleSetResponse struct{}

type DescribeReceiptRuleSetRequest struct {
	RuleSetName string
}

type DescribeReceiptRuleSetResponse struct {
	Metadata ReceiptRuleSetMetadata
	Rules    []ReceiptRule
}

type ReceiptRuleSetMetadata struct {
	Name             string
	CreatedTimestamp protocol.Time
}

type ReceiptRule struct {
	Name        string
	Enabled     bool
	TlsPolicy   string
	Recipients  []string
	Actions     []ReceiptAction
	ScanEnabled bool
}

type ReceiptAction struct {
	S3Action        S3Action        `json:",omitempty"`
	BounceAction    BounceAction    `json:",omitempty"`
	WorkmailAction  WorkmailAction  `json:",omitempty"`
	LambdaAction    LambdaAction    `json:",omitempty"`
	StopAction      StopAction      `json:",omitempty"`
	AddHeaderAction AddHeaderAction `json:",omitempty"`
	SNSAction       SNSAction       `json:",omitempty"`
	ConnectAction   ConnectAction   `json:",omitempty"`
}

type S3Action struct {
	TopicArn        string
	BucketName      string
	ObjectKeyPrefix string
	KmsKeyArn       string
	IamRoleArn      string
}

type BounceAction struct {
	TopicArn      string
	SmtpReplyCode string
	StatusCode    string
	Message       string
	Sender        string
}

type WorkmailAction struct {
	TopicArn        string
	OrganizationArn string
}

type LambdaAction struct {
	TopicArn       string
	FunctionArn    string
	InvocationType string
}

type StopAction struct {
	Scope    string
	TopicArn string
}

type AddHeaderAction struct {
	HeaderName  string
	HeaderValue string
}

type SNSAction struct {
	TopicArn string
	Encoding string
}

type ConnectAction struct {
	InstanceARN string
	IAMRoleARN  string
}

type ListReceiptRuleSetsRequest struct {
	NextToken string `json:",omitempty"`
}

type ListReceiptRuleSetsResponse struct {
	RuleSets  []ReceiptRuleSetMetadata
	NextToken string `json:",omitempty"`
}

type SetActiveReceiptRuleSetRequest struct {
	RuleSetName *string
}

type SetActiveReceiptRuleSetResponse struct{}

type DescribeActiveReceiptRuleSetRequest struct{}

type DescribeActiveReceiptRuleSetResponse struct {
	Metadata ReceiptRuleSetMetadata
	Rules    []ReceiptRule
}

type CreateReceiptRuleRequest struct {
	RuleSetName string
	After       *string
	Rule        ReceiptRule
}

type CreateReceiptRuleResponse struct{}

type UpdateReceiptRuleRequest struct {
	RuleSetName string
	Rule        ReceiptRule
}

type UpdateReceiptRuleResponse struct{}

type DeleteReceiptRuleRequest struct {
	RuleSetName string
	RuleName    string
}

type DeleteReceiptRuleResponse struct{}

type DescribeReceiptRuleRequest struct {
	RuleSetName string
	RuleName    string
}

type DescribeReceiptRuleResponse struct {
	Rule ReceiptRule
}

type SetReceiptRulePositionRequest struct {
	RuleSetName string
	RuleName    string
	After       *string
}

type SetReceiptRulePositionResponse struct{}

type ReorderReceiptRuleSetRequest struct {
	RuleSetName string
	RuleNames   []string
}

type ReorderReceiptRuleSetResponse struct{}

type CloneReceiptRuleSetRequest struct {
	RuleSetName         string
	OriginalRuleSetName string
}

type CloneReceiptRuleSetResponse struct{}
