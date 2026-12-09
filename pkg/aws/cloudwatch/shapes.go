// Wire structures derived from the AWS CloudWatch Smithy model at
// github.com/aws/api-models-aws commit 00963cb6e3bd2cee061a279682a744bf54e544b2.
package cloudwatch

import "github.com/6cclab/stackyard/pkg/aws/protocol"

type empty struct{}

type ActionConfiguration struct {
	AlarmTagsPropagation *AlarmTagsPropagation `json:"AlarmTagsPropagation,omitempty"`
}
type AlarmHistoryItem struct {
	AlarmName                  string            `json:"AlarmName,omitempty"`
	AlarmContributorId         string            `json:"AlarmContributorId,omitempty"`
	AlarmType                  string            `json:"AlarmType,omitempty"`
	Timestamp                  *protocol.Time    `json:"Timestamp,omitempty"`
	HistoryItemType            string            `json:"HistoryItemType,omitempty"`
	HistorySummary             string            `json:"HistorySummary,omitempty"`
	HistoryData                string            `json:"HistoryData,omitempty"`
	AlarmContributorAttributes map[string]string `json:"AlarmContributorAttributes,omitempty"`
}
type AlarmTagsPropagation struct {
	Enabled         *bool    `json:"Enabled,omitempty"`
	IncludedTagKeys []string `json:"IncludedTagKeys,omitempty"`
	ExcludedTagKeys []string `json:"ExcludedTagKeys,omitempty"`
}
type AnomalyDetector struct {
	AnomalyDetectorId           string                        `json:"AnomalyDetectorId,omitempty"`
	Namespace                   string                        `json:"Namespace,omitempty"`
	MetricName                  string                        `json:"MetricName,omitempty"`
	Dimensions                  []Dimension                   `json:"Dimensions,omitempty"`
	Stat                        string                        `json:"Stat,omitempty"`
	Configuration               *AnomalyDetectorConfiguration `json:"Configuration,omitempty"`
	StateValue                  string                        `json:"StateValue,omitempty"`
	MetricCharacteristics       *MetricCharacteristics        `json:"MetricCharacteristics,omitempty"`
	SingleMetricAnomalyDetector *SingleMetricAnomalyDetector  `json:"SingleMetricAnomalyDetector,omitempty"`
	MetricMathAnomalyDetector   *MetricMathAnomalyDetector    `json:"MetricMathAnomalyDetector,omitempty"`
}
type AnomalyDetectorConfiguration struct {
	ExcludedTimeRanges       []Range `json:"ExcludedTimeRanges,omitempty"`
	MetricTimezone           string  `json:"MetricTimezone,omitempty"`
	AdaptationSpeed          string  `json:"AdaptationSpeed,omitempty"`
	OutlierFilteringStrength string  `json:"OutlierFilteringStrength,omitempty"`
}
type CompositeAlarm struct {
	ActionsEnabled                     *bool                `json:"ActionsEnabled,omitempty"`
	AlarmActions                       []string             `json:"AlarmActions,omitempty"`
	AlarmArn                           string               `json:"AlarmArn,omitempty"`
	AlarmConfigurationUpdatedTimestamp *protocol.Time       `json:"AlarmConfigurationUpdatedTimestamp,omitempty"`
	AlarmDescription                   string               `json:"AlarmDescription,omitempty"`
	AlarmName                          string               `json:"AlarmName,omitempty"`
	AlarmRule                          string               `json:"AlarmRule,omitempty"`
	InsufficientDataActions            []string             `json:"InsufficientDataActions,omitempty"`
	OKActions                          []string             `json:"OKActions,omitempty"`
	StateReason                        string               `json:"StateReason,omitempty"`
	StateReasonData                    string               `json:"StateReasonData,omitempty"`
	StateUpdatedTimestamp              *protocol.Time       `json:"StateUpdatedTimestamp,omitempty"`
	StateValue                         string               `json:"StateValue,omitempty"`
	StateTransitionedTimestamp         *protocol.Time       `json:"StateTransitionedTimestamp,omitempty"`
	ActionsSuppressedBy                string               `json:"ActionsSuppressedBy,omitempty"`
	ActionsSuppressedReason            string               `json:"ActionsSuppressedReason,omitempty"`
	ActionsSuppressor                  string               `json:"ActionsSuppressor,omitempty"`
	ActionsSuppressorWaitPeriod        *int32               `json:"ActionsSuppressorWaitPeriod,omitempty"`
	ActionsSuppressorExtensionPeriod   *int32               `json:"ActionsSuppressorExtensionPeriod,omitempty"`
	ActionConfiguration                *ActionConfiguration `json:"ActionConfiguration,omitempty"`
}
type DashboardEntry struct {
	DashboardName string         `json:"DashboardName,omitempty"`
	DashboardArn  string         `json:"DashboardArn,omitempty"`
	LastModified  *protocol.Time `json:"LastModified,omitempty"`
	Size          *int64         `json:"Size,omitempty"`
}
type DashboardValidationMessage struct {
	DataPath string `json:"DataPath,omitempty"`
	Message  string `json:"Message,omitempty"`
}
type Datapoint struct {
	Timestamp          *protocol.Time     `json:"Timestamp,omitempty"`
	SampleCount        *float64           `json:"SampleCount,omitempty"`
	Average            *float64           `json:"Average,omitempty"`
	Sum                *float64           `json:"Sum,omitempty"`
	Minimum            *float64           `json:"Minimum,omitempty"`
	Maximum            *float64           `json:"Maximum,omitempty"`
	Unit               string             `json:"Unit,omitempty"`
	ExtendedStatistics map[string]float64 `json:"ExtendedStatistics,omitempty"`
}
type DeleteAlarmsInput struct {
	AlarmNames []string `json:"AlarmNames,omitempty"`
}
type DeleteAnomalyDetectorInput struct {
	AnomalyDetectorId           string                       `json:"AnomalyDetectorId,omitempty"`
	Namespace                   string                       `json:"Namespace,omitempty"`
	MetricName                  string                       `json:"MetricName,omitempty"`
	Dimensions                  []Dimension                  `json:"Dimensions,omitempty"`
	Stat                        string                       `json:"Stat,omitempty"`
	SingleMetricAnomalyDetector *SingleMetricAnomalyDetector `json:"SingleMetricAnomalyDetector,omitempty"`
	MetricMathAnomalyDetector   *MetricMathAnomalyDetector   `json:"MetricMathAnomalyDetector,omitempty"`
}
type DeleteAnomalyDetectorOutput struct {
}
type DeleteDashboardsInput struct {
	DashboardNames []string `json:"DashboardNames,omitempty"`
}
type DeleteDashboardsOutput struct {
}
type DeleteInsightRulesInput struct {
	RuleNames []string `json:"RuleNames,omitempty"`
}
type DeleteInsightRulesOutput struct {
	Failures []PartialFailure `json:"Failures,omitempty"`
}
type DeleteMetricStreamInput struct {
	Name string `json:"Name,omitempty"`
}
type DeleteMetricStreamOutput struct {
}
type DescribeAlarmHistoryInput struct {
	AlarmName          string         `json:"AlarmName,omitempty"`
	AlarmContributorId string         `json:"AlarmContributorId,omitempty"`
	AlarmTypes         []string       `json:"AlarmTypes,omitempty"`
	HistoryItemType    string         `json:"HistoryItemType,omitempty"`
	StartDate          *protocol.Time `json:"StartDate,omitempty"`
	EndDate            *protocol.Time `json:"EndDate,omitempty"`
	MaxRecords         *int32         `json:"MaxRecords,omitempty"`
	NextToken          string         `json:"NextToken,omitempty"`
	ScanBy             string         `json:"ScanBy,omitempty"`
}
type DescribeAlarmHistoryOutput struct {
	AlarmHistoryItems []AlarmHistoryItem `json:"AlarmHistoryItems,omitempty"`
	NextToken         string             `json:"NextToken,omitempty"`
}
type DescribeAlarmsForMetricInput struct {
	MetricName        string      `json:"MetricName,omitempty"`
	Namespace         string      `json:"Namespace,omitempty"`
	Statistic         string      `json:"Statistic,omitempty"`
	ExtendedStatistic string      `json:"ExtendedStatistic,omitempty"`
	Dimensions        []Dimension `json:"Dimensions,omitempty"`
	Period            *int32      `json:"Period,omitempty"`
	Unit              string      `json:"Unit,omitempty"`
}
type DescribeAlarmsForMetricOutput struct {
	MetricAlarms []MetricAlarm `json:"MetricAlarms,omitempty"`
}
type DescribeAlarmsInput struct {
	AlarmNames          []string `json:"AlarmNames,omitempty"`
	AlarmNamePrefix     string   `json:"AlarmNamePrefix,omitempty"`
	AlarmTypes          []string `json:"AlarmTypes,omitempty"`
	ChildrenOfAlarmName string   `json:"ChildrenOfAlarmName,omitempty"`
	ParentsOfAlarmName  string   `json:"ParentsOfAlarmName,omitempty"`
	StateValue          string   `json:"StateValue,omitempty"`
	ActionPrefix        string   `json:"ActionPrefix,omitempty"`
	MaxRecords          *int32   `json:"MaxRecords,omitempty"`
	NextToken           string   `json:"NextToken,omitempty"`
}
type DescribeAlarmsOutput struct {
	CompositeAlarms []CompositeAlarm `json:"CompositeAlarms,omitempty"`
	MetricAlarms    []MetricAlarm    `json:"MetricAlarms,omitempty"`
	LogAlarms       []LogAlarm       `json:"LogAlarms,omitempty"`
	NextToken       string           `json:"NextToken,omitempty"`
}
type DescribeAnomalyDetectorsInput struct {
	AnomalyDetectorIds   []string    `json:"AnomalyDetectorIds,omitempty"`
	NextToken            string      `json:"NextToken,omitempty"`
	MaxResults           *int32      `json:"MaxResults,omitempty"`
	Namespace            string      `json:"Namespace,omitempty"`
	MetricName           string      `json:"MetricName,omitempty"`
	Dimensions           []Dimension `json:"Dimensions,omitempty"`
	AnomalyDetectorTypes []string    `json:"AnomalyDetectorTypes,omitempty"`
}
type DescribeAnomalyDetectorsOutput struct {
	AnomalyDetectors []AnomalyDetector `json:"AnomalyDetectors,omitempty"`
	NextToken        string            `json:"NextToken,omitempty"`
}
type DescribeInsightRulesInput struct {
	NextToken  string `json:"NextToken,omitempty"`
	MaxResults *int32 `json:"MaxResults,omitempty"`
}
type DescribeInsightRulesOutput struct {
	NextToken    string        `json:"NextToken,omitempty"`
	InsightRules []InsightRule `json:"InsightRules,omitempty"`
}
type Dimension struct {
	Name  string `json:"Name,omitempty"`
	Value string `json:"Value,omitempty"`
}
type DimensionFilter struct {
	Name  string `json:"Name,omitempty"`
	Value string `json:"Value,omitempty"`
}
type DisableAlarmActionsInput struct {
	AlarmNames []string `json:"AlarmNames,omitempty"`
}
type DisableInsightRulesInput struct {
	RuleNames []string `json:"RuleNames,omitempty"`
}
type DisableInsightRulesOutput struct {
	Failures []PartialFailure `json:"Failures,omitempty"`
}
type EnableAlarmActionsInput struct {
	AlarmNames []string `json:"AlarmNames,omitempty"`
}
type EnableInsightRulesInput struct {
	RuleNames []string `json:"RuleNames,omitempty"`
}
type EnableInsightRulesOutput struct {
	Failures []PartialFailure `json:"Failures,omitempty"`
}
type Entity struct {
	KeyAttributes map[string]string `json:"KeyAttributes,omitempty"`
	Attributes    map[string]string `json:"Attributes,omitempty"`
}
type EntityMetricData struct {
	Entity     *Entity       `json:"Entity,omitempty"`
	MetricData []MetricDatum `json:"MetricData,omitempty"`
}
type GetDashboardInput struct {
	DashboardName string `json:"DashboardName,omitempty"`
}
type GetDashboardOutput struct {
	DashboardArn  string `json:"DashboardArn,omitempty"`
	DashboardBody string `json:"DashboardBody,omitempty"`
	DashboardName string `json:"DashboardName,omitempty"`
}
type GetMetricDataInput struct {
	MetricDataQueries []MetricDataQuery `json:"MetricDataQueries,omitempty"`
	StartTime         *protocol.Time    `json:"StartTime,omitempty"`
	EndTime           *protocol.Time    `json:"EndTime,omitempty"`
	NextToken         string            `json:"NextToken,omitempty"`
	ScanBy            string            `json:"ScanBy,omitempty"`
	MaxDatapoints     *int32            `json:"MaxDatapoints,omitempty"`
	LabelOptions      *LabelOptions     `json:"LabelOptions,omitempty"`
}
type GetMetricDataOutput struct {
	MetricDataResults []MetricDataResult `json:"MetricDataResults,omitempty"`
	NextToken         string             `json:"NextToken,omitempty"`
	Messages          []MessageData      `json:"Messages,omitempty"`
}
type GetMetricStatisticsInput struct {
	Namespace          string         `json:"Namespace,omitempty"`
	MetricName         string         `json:"MetricName,omitempty"`
	Dimensions         []Dimension    `json:"Dimensions,omitempty"`
	StartTime          *protocol.Time `json:"StartTime,omitempty"`
	EndTime            *protocol.Time `json:"EndTime,omitempty"`
	Period             *int32         `json:"Period,omitempty"`
	Statistics         []string       `json:"Statistics,omitempty"`
	ExtendedStatistics []string       `json:"ExtendedStatistics,omitempty"`
	Unit               string         `json:"Unit,omitempty"`
}
type GetMetricStatisticsOutput struct {
	Label      string      `json:"Label,omitempty"`
	Datapoints []Datapoint `json:"Datapoints,omitempty"`
}
type GetMetricStreamInput struct {
	Name string `json:"Name,omitempty"`
}
type GetMetricStreamOutput struct {
	Arn                          string                                `json:"Arn,omitempty"`
	Name                         string                                `json:"Name,omitempty"`
	IncludeFilters               []MetricStreamFilter                  `json:"IncludeFilters,omitempty"`
	ExcludeFilters               []MetricStreamFilter                  `json:"ExcludeFilters,omitempty"`
	FirehoseArn                  string                                `json:"FirehoseArn,omitempty"`
	RoleArn                      string                                `json:"RoleArn,omitempty"`
	State                        string                                `json:"State,omitempty"`
	CreationDate                 *protocol.Time                        `json:"CreationDate,omitempty"`
	LastUpdateDate               *protocol.Time                        `json:"LastUpdateDate,omitempty"`
	OutputFormat                 string                                `json:"OutputFormat,omitempty"`
	StatisticsConfigurations     []MetricStreamStatisticsConfiguration `json:"StatisticsConfigurations,omitempty"`
	IncludeLinkedAccountsMetrics *bool                                 `json:"IncludeLinkedAccountsMetrics,omitempty"`
}
type InsightRule struct {
	Name                   string `json:"Name,omitempty"`
	State                  string `json:"State,omitempty"`
	Schema                 string `json:"Schema,omitempty"`
	Definition             string `json:"Definition,omitempty"`
	ManagedRule            *bool  `json:"ManagedRule,omitempty"`
	ApplyOnTransformedLogs *bool  `json:"ApplyOnTransformedLogs,omitempty"`
}
type LabelOptions struct {
	Timezone string `json:"Timezone,omitempty"`
}
type ListDashboardsInput struct {
	DashboardNamePrefix string `json:"DashboardNamePrefix,omitempty"`
	NextToken           string `json:"NextToken,omitempty"`
}
type ListDashboardsOutput struct {
	DashboardEntries []DashboardEntry `json:"DashboardEntries,omitempty"`
	NextToken        string           `json:"NextToken,omitempty"`
}
type ListMetricStreamsInput struct {
	NextToken  string `json:"NextToken,omitempty"`
	MaxResults *int32 `json:"MaxResults,omitempty"`
}
type ListMetricStreamsOutput struct {
	NextToken string              `json:"NextToken,omitempty"`
	Entries   []MetricStreamEntry `json:"Entries,omitempty"`
}
type ListMetricsInput struct {
	Namespace             string            `json:"Namespace,omitempty"`
	MetricName            string            `json:"MetricName,omitempty"`
	Dimensions            []DimensionFilter `json:"Dimensions,omitempty"`
	NextToken             string            `json:"NextToken,omitempty"`
	RecentlyActive        string            `json:"RecentlyActive,omitempty"`
	IncludeLinkedAccounts *bool             `json:"IncludeLinkedAccounts,omitempty"`
	OwningAccount         string            `json:"OwningAccount,omitempty"`
}
type ListMetricsOutput struct {
	Metrics        []Metric `json:"Metrics,omitempty"`
	NextToken      string   `json:"NextToken,omitempty"`
	OwningAccounts []string `json:"OwningAccounts,omitempty"`
}
type ListTagsForResourceInput struct {
	ResourceARN string `json:"ResourceARN,omitempty"`
}
type ListTagsForResourceOutput struct {
	Tags []Tag `json:"Tags,omitempty"`
}
type LogAlarm struct {
	AlarmName                          string                       `json:"AlarmName,omitempty"`
	AlarmArn                           string                       `json:"AlarmArn,omitempty"`
	AlarmDescription                   string                       `json:"AlarmDescription,omitempty"`
	AlarmConfigurationUpdatedTimestamp *protocol.Time               `json:"AlarmConfigurationUpdatedTimestamp,omitempty"`
	ActionsEnabled                     *bool                        `json:"ActionsEnabled,omitempty"`
	OKActions                          []string                     `json:"OKActions,omitempty"`
	AlarmActions                       []string                     `json:"AlarmActions,omitempty"`
	InsufficientDataActions            []string                     `json:"InsufficientDataActions,omitempty"`
	StateValue                         string                       `json:"StateValue,omitempty"`
	StateReason                        string                       `json:"StateReason,omitempty"`
	StateReasonData                    string                       `json:"StateReasonData,omitempty"`
	StateUpdatedTimestamp              *protocol.Time               `json:"StateUpdatedTimestamp,omitempty"`
	ScheduledQueryConfiguration        *ScheduledQueryConfiguration `json:"ScheduledQueryConfiguration,omitempty"`
	QueryResultsToEvaluate             *int32                       `json:"QueryResultsToEvaluate,omitempty"`
	QueryResultsToAlarm                *int32                       `json:"QueryResultsToAlarm,omitempty"`
	Threshold                          *float64                     `json:"Threshold,omitempty"`
	ComparisonOperator                 string                       `json:"ComparisonOperator,omitempty"`
	TreatMissingData                   string                       `json:"TreatMissingData,omitempty"`
	StateTransitionedTimestamp         *protocol.Time               `json:"StateTransitionedTimestamp,omitempty"`
	EvaluationState                    string                       `json:"EvaluationState,omitempty"`
	ActionLogLineCount                 *int32                       `json:"ActionLogLineCount,omitempty"`
	ActionLogLineRoleArn               string                       `json:"ActionLogLineRoleArn,omitempty"`
	WarmUpConfiguration                *WarmUpConfiguration         `json:"WarmUpConfiguration,omitempty"`
	ActionConfiguration                *ActionConfiguration         `json:"ActionConfiguration,omitempty"`
}
type MessageData struct {
	Code  string `json:"Code,omitempty"`
	Value string `json:"Value,omitempty"`
}
type Metric struct {
	Namespace  string      `json:"Namespace,omitempty"`
	MetricName string      `json:"MetricName,omitempty"`
	Dimensions []Dimension `json:"Dimensions,omitempty"`
}
type MetricAlarm struct {
	AlarmName                          string               `json:"AlarmName,omitempty"`
	AlarmArn                           string               `json:"AlarmArn,omitempty"`
	AlarmDescription                   string               `json:"AlarmDescription,omitempty"`
	AlarmConfigurationUpdatedTimestamp *protocol.Time       `json:"AlarmConfigurationUpdatedTimestamp,omitempty"`
	ActionsEnabled                     *bool                `json:"ActionsEnabled,omitempty"`
	OKActions                          []string             `json:"OKActions,omitempty"`
	AlarmActions                       []string             `json:"AlarmActions,omitempty"`
	InsufficientDataActions            []string             `json:"InsufficientDataActions,omitempty"`
	StateValue                         string               `json:"StateValue,omitempty"`
	StateReason                        string               `json:"StateReason,omitempty"`
	StateReasonData                    string               `json:"StateReasonData,omitempty"`
	StateUpdatedTimestamp              *protocol.Time       `json:"StateUpdatedTimestamp,omitempty"`
	MetricName                         string               `json:"MetricName,omitempty"`
	Namespace                          string               `json:"Namespace,omitempty"`
	Statistic                          string               `json:"Statistic,omitempty"`
	ExtendedStatistic                  string               `json:"ExtendedStatistic,omitempty"`
	Dimensions                         []Dimension          `json:"Dimensions,omitempty"`
	Period                             *int32               `json:"Period,omitempty"`
	Unit                               string               `json:"Unit,omitempty"`
	EvaluationPeriods                  *int32               `json:"EvaluationPeriods,omitempty"`
	DatapointsToAlarm                  *int32               `json:"DatapointsToAlarm,omitempty"`
	Threshold                          *float64             `json:"Threshold,omitempty"`
	ComparisonOperator                 string               `json:"ComparisonOperator,omitempty"`
	TreatMissingData                   string               `json:"TreatMissingData,omitempty"`
	EvaluateLowSampleCountPercentile   string               `json:"EvaluateLowSampleCountPercentile,omitempty"`
	Metrics                            []MetricDataQuery    `json:"Metrics,omitempty"`
	ThresholdMetricId                  string               `json:"ThresholdMetricId,omitempty"`
	EvaluationState                    string               `json:"EvaluationState,omitempty"`
	StateTransitionedTimestamp         *protocol.Time       `json:"StateTransitionedTimestamp,omitempty"`
	EvaluationWindow                   map[string]string    `json:"EvaluationWindow,omitempty"`
	WarmUpConfiguration                *WarmUpConfiguration `json:"WarmUpConfiguration,omitempty"`
	EvaluationCriteria                 map[string]string    `json:"EvaluationCriteria,omitempty"`
	EvaluationInterval                 *int32               `json:"EvaluationInterval,omitempty"`
	ActionConfiguration                *ActionConfiguration `json:"ActionConfiguration,omitempty"`
}
type MetricCharacteristics struct {
	PeriodicSpikes *bool `json:"PeriodicSpikes,omitempty"`
}
type MetricDataQuery struct {
	Id         string      `json:"Id,omitempty"`
	MetricStat *MetricStat `json:"MetricStat,omitempty"`
	Expression string      `json:"Expression,omitempty"`
	Label      string      `json:"Label,omitempty"`
	ReturnData *bool       `json:"ReturnData,omitempty"`
	Period     *int32      `json:"Period,omitempty"`
	AccountId  string      `json:"AccountId,omitempty"`
}
type MetricDataResult struct {
	Id         string          `json:"Id,omitempty"`
	Label      string          `json:"Label,omitempty"`
	Timestamps []protocol.Time `json:"Timestamps,omitempty"`
	Values     []float64       `json:"Values,omitempty"`
	StatusCode string          `json:"StatusCode,omitempty"`
	Messages   []MessageData   `json:"Messages,omitempty"`
}
type MetricDatum struct {
	MetricName        string         `json:"MetricName,omitempty"`
	Dimensions        []Dimension    `json:"Dimensions,omitempty"`
	Timestamp         *protocol.Time `json:"Timestamp,omitempty"`
	Value             *float64       `json:"Value,omitempty"`
	StatisticValues   *StatisticSet  `json:"StatisticValues,omitempty"`
	Values            []float64      `json:"Values,omitempty"`
	Counts            []float64      `json:"Counts,omitempty"`
	Unit              string         `json:"Unit,omitempty"`
	StorageResolution *int32         `json:"StorageResolution,omitempty"`
}
type MetricMathAnomalyDetector struct {
	MetricDataQueries []MetricDataQuery `json:"MetricDataQueries,omitempty"`
}
type MetricStat struct {
	Metric *Metric `json:"Metric,omitempty"`
	Period *int32  `json:"Period,omitempty"`
	Stat   string  `json:"Stat,omitempty"`
	Unit   string  `json:"Unit,omitempty"`
}
type MetricStreamEntry struct {
	Arn            string         `json:"Arn,omitempty"`
	CreationDate   *protocol.Time `json:"CreationDate,omitempty"`
	LastUpdateDate *protocol.Time `json:"LastUpdateDate,omitempty"`
	Name           string         `json:"Name,omitempty"`
	FirehoseArn    string         `json:"FirehoseArn,omitempty"`
	State          string         `json:"State,omitempty"`
	OutputFormat   string         `json:"OutputFormat,omitempty"`
}
type MetricStreamFilter struct {
	Namespace   string   `json:"Namespace,omitempty"`
	MetricNames []string `json:"MetricNames,omitempty"`
}
type MetricStreamStatisticsConfiguration struct {
	IncludeMetrics       []MetricStreamStatisticsMetric `json:"IncludeMetrics,omitempty"`
	AdditionalStatistics []string                       `json:"AdditionalStatistics,omitempty"`
}
type MetricStreamStatisticsMetric struct {
	Namespace  string `json:"Namespace,omitempty"`
	MetricName string `json:"MetricName,omitempty"`
}
type PartialFailure struct {
	FailureResource    string `json:"FailureResource,omitempty"`
	ExceptionType      string `json:"ExceptionType,omitempty"`
	FailureCode        string `json:"FailureCode,omitempty"`
	FailureDescription string `json:"FailureDescription,omitempty"`
}
type PutAnomalyDetectorInput struct {
	Namespace                   string                        `json:"Namespace,omitempty"`
	MetricName                  string                        `json:"MetricName,omitempty"`
	Dimensions                  []Dimension                   `json:"Dimensions,omitempty"`
	Stat                        string                        `json:"Stat,omitempty"`
	Configuration               *AnomalyDetectorConfiguration `json:"Configuration,omitempty"`
	MetricCharacteristics       *MetricCharacteristics        `json:"MetricCharacteristics,omitempty"`
	SingleMetricAnomalyDetector *SingleMetricAnomalyDetector  `json:"SingleMetricAnomalyDetector,omitempty"`
	MetricMathAnomalyDetector   *MetricMathAnomalyDetector    `json:"MetricMathAnomalyDetector,omitempty"`
}
type PutAnomalyDetectorOutput struct {
	AnomalyDetectorId string `json:"AnomalyDetectorId,omitempty"`
}
type PutCompositeAlarmInput struct {
	ActionsEnabled                   *bool                `json:"ActionsEnabled,omitempty"`
	AlarmActions                     []string             `json:"AlarmActions,omitempty"`
	AlarmDescription                 string               `json:"AlarmDescription,omitempty"`
	AlarmName                        string               `json:"AlarmName,omitempty"`
	AlarmRule                        string               `json:"AlarmRule,omitempty"`
	InsufficientDataActions          []string             `json:"InsufficientDataActions,omitempty"`
	OKActions                        []string             `json:"OKActions,omitempty"`
	Tags                             []Tag                `json:"Tags,omitempty"`
	ActionsSuppressor                string               `json:"ActionsSuppressor,omitempty"`
	ActionsSuppressorWaitPeriod      *int32               `json:"ActionsSuppressorWaitPeriod,omitempty"`
	ActionsSuppressorExtensionPeriod *int32               `json:"ActionsSuppressorExtensionPeriod,omitempty"`
	ActionConfiguration              *ActionConfiguration `json:"ActionConfiguration,omitempty"`
}
type PutDashboardInput struct {
	DashboardName string `json:"DashboardName,omitempty"`
	DashboardBody string `json:"DashboardBody,omitempty"`
	Tags          []Tag  `json:"Tags,omitempty"`
}
type PutDashboardOutput struct {
	DashboardValidationMessages []DashboardValidationMessage `json:"DashboardValidationMessages,omitempty"`
}
type PutInsightRuleInput struct {
	RuleName               string `json:"RuleName,omitempty"`
	RuleState              string `json:"RuleState,omitempty"`
	RuleDefinition         string `json:"RuleDefinition,omitempty"`
	Tags                   []Tag  `json:"Tags,omitempty"`
	ApplyOnTransformedLogs *bool  `json:"ApplyOnTransformedLogs,omitempty"`
}
type PutInsightRuleOutput struct {
}
type PutMetricAlarmInput struct {
	AlarmName                        string               `json:"AlarmName,omitempty"`
	AlarmDescription                 string               `json:"AlarmDescription,omitempty"`
	ActionsEnabled                   *bool                `json:"ActionsEnabled,omitempty"`
	OKActions                        []string             `json:"OKActions,omitempty"`
	AlarmActions                     []string             `json:"AlarmActions,omitempty"`
	InsufficientDataActions          []string             `json:"InsufficientDataActions,omitempty"`
	MetricName                       string               `json:"MetricName,omitempty"`
	Namespace                        string               `json:"Namespace,omitempty"`
	Statistic                        string               `json:"Statistic,omitempty"`
	ExtendedStatistic                string               `json:"ExtendedStatistic,omitempty"`
	Dimensions                       []Dimension          `json:"Dimensions,omitempty"`
	Period                           *int32               `json:"Period,omitempty"`
	Unit                             string               `json:"Unit,omitempty"`
	EvaluationPeriods                *int32               `json:"EvaluationPeriods,omitempty"`
	DatapointsToAlarm                *int32               `json:"DatapointsToAlarm,omitempty"`
	Threshold                        *float64             `json:"Threshold,omitempty"`
	ComparisonOperator               string               `json:"ComparisonOperator,omitempty"`
	TreatMissingData                 string               `json:"TreatMissingData,omitempty"`
	EvaluateLowSampleCountPercentile string               `json:"EvaluateLowSampleCountPercentile,omitempty"`
	Metrics                          []MetricDataQuery    `json:"Metrics,omitempty"`
	Tags                             []Tag                `json:"Tags,omitempty"`
	ThresholdMetricId                string               `json:"ThresholdMetricId,omitempty"`
	EvaluationWindow                 map[string]string    `json:"EvaluationWindow,omitempty"`
	WarmUpConfiguration              *WarmUpConfiguration `json:"WarmUpConfiguration,omitempty"`
	EvaluationCriteria               map[string]string    `json:"EvaluationCriteria,omitempty"`
	EvaluationInterval               *int32               `json:"EvaluationInterval,omitempty"`
	ActionConfiguration              *ActionConfiguration `json:"ActionConfiguration,omitempty"`
}
type PutMetricDataInput struct {
	Namespace              string             `json:"Namespace,omitempty"`
	MetricData             []MetricDatum      `json:"MetricData,omitempty"`
	EntityMetricData       []EntityMetricData `json:"EntityMetricData,omitempty"`
	StrictEntityValidation *bool              `json:"StrictEntityValidation,omitempty"`
}
type PutMetricStreamInput struct {
	Name                         string                                `json:"Name,omitempty"`
	IncludeFilters               []MetricStreamFilter                  `json:"IncludeFilters,omitempty"`
	ExcludeFilters               []MetricStreamFilter                  `json:"ExcludeFilters,omitempty"`
	FirehoseArn                  string                                `json:"FirehoseArn,omitempty"`
	RoleArn                      string                                `json:"RoleArn,omitempty"`
	OutputFormat                 string                                `json:"OutputFormat,omitempty"`
	Tags                         []Tag                                 `json:"Tags,omitempty"`
	StatisticsConfigurations     []MetricStreamStatisticsConfiguration `json:"StatisticsConfigurations,omitempty"`
	IncludeLinkedAccountsMetrics *bool                                 `json:"IncludeLinkedAccountsMetrics,omitempty"`
}
type PutMetricStreamOutput struct {
	Arn string `json:"Arn,omitempty"`
}
type Range struct {
	StartTime *protocol.Time `json:"StartTime,omitempty"`
	EndTime   *protocol.Time `json:"EndTime,omitempty"`
}
type ScheduleConfiguration struct {
	ScheduleExpression string `json:"ScheduleExpression,omitempty"`
	StartTimeOffset    *int64 `json:"StartTimeOffset,omitempty"`
	EndTimeOffset      *int64 `json:"EndTimeOffset,omitempty"`
}
type ScheduledQueryConfiguration struct {
	QueryString           string                 `json:"QueryString,omitempty"`
	LogGroupIdentifiers   []string               `json:"LogGroupIdentifiers,omitempty"`
	QueryARN              string                 `json:"QueryARN,omitempty"`
	ScheduledQueryRoleARN string                 `json:"ScheduledQueryRoleARN,omitempty"`
	ScheduleConfiguration *ScheduleConfiguration `json:"ScheduleConfiguration,omitempty"`
	AggregationExpression string                 `json:"AggregationExpression,omitempty"`
	Tags                  []Tag                  `json:"Tags,omitempty"`
}
type SetAlarmStateInput struct {
	AlarmName       string `json:"AlarmName,omitempty"`
	StateValue      string `json:"StateValue,omitempty"`
	StateReason     string `json:"StateReason,omitempty"`
	StateReasonData string `json:"StateReasonData,omitempty"`
}
type SingleMetricAnomalyDetector struct {
	AccountId  string      `json:"AccountId,omitempty"`
	Namespace  string      `json:"Namespace,omitempty"`
	MetricName string      `json:"MetricName,omitempty"`
	Dimensions []Dimension `json:"Dimensions,omitempty"`
	Stat       string      `json:"Stat,omitempty"`
}
type StartMetricStreamsInput struct {
	Names []string `json:"Names,omitempty"`
}
type StartMetricStreamsOutput struct {
}
type StatisticSet struct {
	SampleCount *float64 `json:"SampleCount,omitempty"`
	Sum         *float64 `json:"Sum,omitempty"`
	Minimum     *float64 `json:"Minimum,omitempty"`
	Maximum     *float64 `json:"Maximum,omitempty"`
}
type StopMetricStreamsInput struct {
	Names []string `json:"Names,omitempty"`
}
type StopMetricStreamsOutput struct {
}
type Tag struct {
	Key   string `json:"Key,omitempty"`
	Value string `json:"Value,omitempty"`
}
type TagResourceInput struct {
	ResourceARN string `json:"ResourceARN,omitempty"`
	Tags        []Tag  `json:"Tags,omitempty"`
}
type TagResourceOutput struct {
}
type UntagResourceInput struct {
	ResourceARN string   `json:"ResourceARN,omitempty"`
	TagKeys     []string `json:"TagKeys,omitempty"`
}
type UntagResourceOutput struct {
}
type WarmUpConfiguration struct {
	WarmUpPeriodDurationInMinutes            *int32 `json:"WarmUpPeriodDurationInMinutes,omitempty"`
	OnlyStartEvaluatingAfterWarmUpPeriodEnds *bool  `json:"OnlyStartEvaluatingAfterWarmUpPeriodEnds,omitempty"`
}

func (s *Service) register() {
	protocol.Register(s.table, "PutMetricData", s.putMetricData)
	protocol.Register(s.table, "ListMetrics", s.listMetrics)
	protocol.Register(s.table, "GetMetricStatistics", s.getMetricStatistics)
	s.table.KeepAuthorizer = true
	protocol.Register(s.table, "GetMetricData", s.getMetricData)
	s.table.KeepAuthorizer = false
	protocol.Register(s.table, "PutMetricAlarm", s.putMetricAlarm)
	protocol.Register(s.table, "PutCompositeAlarm", s.putCompositeAlarm)
	protocol.Register(s.table, "DescribeAlarms", s.describeAlarms)
	protocol.Register(s.table, "DescribeAlarmsForMetric", s.describeAlarmsForMetric)
	protocol.Register(s.table, "DescribeAlarmHistory", s.describeAlarmHistory)
	protocol.Register(s.table, "DeleteAlarms", s.deleteAlarms)
	protocol.Register(s.table, "SetAlarmState", s.setAlarmState)
	protocol.Register(s.table, "EnableAlarmActions", s.enableAlarmActions)
	protocol.Register(s.table, "DisableAlarmActions", s.disableAlarmActions)
	protocol.Register(s.table, "TagResource", s.tagResource)
	protocol.Register(s.table, "UntagResource", s.untagResource)
	protocol.Register(s.table, "ListTagsForResource", s.listTagsForResource)
	protocol.Register(s.table, "PutDashboard", s.putDashboard)
	protocol.Register(s.table, "GetDashboard", s.getDashboard)
	protocol.Register(s.table, "ListDashboards", s.listDashboards)
	protocol.Register(s.table, "DeleteDashboards", s.deleteDashboards)
	protocol.Register(s.table, "PutAnomalyDetector", s.putAnomalyDetector)
	protocol.Register(s.table, "DescribeAnomalyDetectors", s.describeAnomalyDetectors)
	protocol.Register(s.table, "DeleteAnomalyDetector", s.deleteAnomalyDetector)
	protocol.Register(s.table, "PutMetricStream", s.putMetricStream)
	protocol.Register(s.table, "GetMetricStream", s.getMetricStream)
	protocol.Register(s.table, "ListMetricStreams", s.listMetricStreams)
	protocol.Register(s.table, "DeleteMetricStream", s.deleteMetricStream)
	protocol.Register(s.table, "StartMetricStreams", s.startMetricStreams)
	protocol.Register(s.table, "StopMetricStreams", s.stopMetricStreams)
	protocol.Register(s.table, "GetInsightRuleReport", s.getInsightRuleReport)
	protocol.Register(s.table, "PutInsightRule", s.putInsightRule)
	protocol.Register(s.table, "DescribeInsightRules", s.describeInsightRules)
	protocol.Register(s.table, "DeleteInsightRules", s.deleteInsightRules)
	protocol.Register(s.table, "EnableInsightRules", s.enableInsightRules)
	protocol.Register(s.table, "DisableInsightRules", s.disableInsightRules)
}
