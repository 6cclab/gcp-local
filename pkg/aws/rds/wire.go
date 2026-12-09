// Code generated from the AWS RDS Smithy model (2014-10-31), Apache-2.0. DO NOT EDIT.

package rds

import "github.com/6cclab/stackyard/pkg/aws/protocol"

type AddTagsToResourceMessage struct {
	ResourceName *string `json:"ResourceName,omitempty"`
	Tags         []Tag   `json:"Tags,omitempty" query:"Tags,member=Tag"`
}

type AdditionalStorageVolume struct {
	VolumeName          *string `json:"VolumeName,omitempty"`
	AllocatedStorage    *int    `json:"AllocatedStorage,omitempty"`
	IOPS                *int    `json:"IOPS,omitempty"`
	MaxAllocatedStorage *int    `json:"MaxAllocatedStorage,omitempty"`
	StorageThroughput   *int    `json:"StorageThroughput,omitempty"`
	StorageType         *string `json:"StorageType,omitempty"`
}

type AdditionalStorageVolumeOutput struct {
	VolumeName                      *string `json:"VolumeName,omitempty"`
	StorageVolumeStatus             *string `json:"StorageVolumeStatus,omitempty"`
	StorageOperationStatus          *string `json:"StorageOperationStatus,omitempty"`
	StorageOperationPercentProgress *int    `json:"StorageOperationPercentProgress,omitempty"`
	AllocatedStorage                *int    `json:"AllocatedStorage,omitempty"`
	IOPS                            *int    `json:"IOPS,omitempty"`
	MaxAllocatedStorage             *int    `json:"MaxAllocatedStorage,omitempty"`
	StorageThroughput               *int    `json:"StorageThroughput,omitempty"`
	StorageType                     *string `json:"StorageType,omitempty"`
}

type AvailabilityZone struct {
	Name *string `json:"Name,omitempty"`
}

type CertificateDetails struct {
	CAIdentifier *string       `json:"CAIdentifier,omitempty"`
	ValidTill    protocol.Time `json:"ValidTill,omitempty"`
}

type CharacterSet struct {
	CharacterSetName        *string `json:"CharacterSetName,omitempty"`
	CharacterSetDescription *string `json:"CharacterSetDescription,omitempty"`
}

type CloudwatchLogsExportConfiguration struct {
	EnableLogTypes  []string `json:"EnableLogTypes,omitempty"`
	DisableLogTypes []string `json:"DisableLogTypes,omitempty"`
}

type ClusterPendingModifiedValues struct {
	PendingCloudwatchLogsExports     *PendingCloudwatchLogsExports  `json:"PendingCloudwatchLogsExports,omitempty"`
	DBClusterIdentifier              *string                        `json:"DBClusterIdentifier,omitempty"`
	MasterUserPassword               *string                        `json:"MasterUserPassword,omitempty"`
	IAMDatabaseAuthenticationEnabled *bool                          `json:"IAMDatabaseAuthenticationEnabled,omitempty"`
	EngineVersion                    *string                        `json:"EngineVersion,omitempty"`
	BackupRetentionPeriod            *int                           `json:"BackupRetentionPeriod,omitempty"`
	StorageType                      *string                        `json:"StorageType,omitempty"`
	AllocatedStorage                 *int                           `json:"AllocatedStorage,omitempty"`
	RdsCustomClusterConfiguration    *RdsCustomClusterConfiguration `json:"RdsCustomClusterConfiguration,omitempty"`
	Iops                             *int                           `json:"Iops,omitempty"`
	CertificateDetails               *CertificateDetails            `json:"CertificateDetails,omitempty"`
}

type CopyDBClusterSnapshotMessage struct {
	SourceDBClusterSnapshotIdentifier *string `json:"SourceDBClusterSnapshotIdentifier,omitempty"`
	TargetDBClusterSnapshotIdentifier *string `json:"TargetDBClusterSnapshotIdentifier,omitempty"`
	KmsKeyId                          *string `json:"KmsKeyId,omitempty"`
	PreSignedUrl                      *string `json:"PreSignedUrl,omitempty"`
	CopyTags                          *bool   `json:"CopyTags,omitempty"`
	Tags                              []Tag   `json:"Tags,omitempty" query:"Tags,member=Tag"`
}

type CopyDBClusterSnapshotResult struct {
	DBClusterSnapshot *DBClusterSnapshot `json:"DBClusterSnapshot,omitempty"`
}

type CopyDBSnapshotMessage struct {
	SourceDBSnapshotIdentifier   *string            `json:"SourceDBSnapshotIdentifier,omitempty"`
	TargetDBSnapshotIdentifier   *string            `json:"TargetDBSnapshotIdentifier,omitempty"`
	KmsKeyId                     *string            `json:"KmsKeyId,omitempty"`
	Tags                         []Tag              `json:"Tags,omitempty" query:"Tags,member=Tag"`
	CopyTags                     *bool              `json:"CopyTags,omitempty"`
	PreSignedUrl                 *string            `json:"PreSignedUrl,omitempty"`
	OptionGroupName              *string            `json:"OptionGroupName,omitempty"`
	TargetCustomAvailabilityZone *string            `json:"TargetCustomAvailabilityZone,omitempty"`
	SnapshotTarget               *string            `json:"SnapshotTarget,omitempty"`
	CopyOptionGroup              *bool              `json:"CopyOptionGroup,omitempty"`
	SnapshotAvailabilityZone     *string            `json:"SnapshotAvailabilityZone,omitempty"`
	TagSpecifications            []TagSpecification `json:"TagSpecifications,omitempty" query:"TagSpecifications,member=item"`
}

type CopyDBSnapshotResult struct {
	DBSnapshot *DBSnapshot `json:"DBSnapshot,omitempty"`
}

type CreateDBClusterMessage struct {
	AvailabilityZones                  []string                          `json:"AvailabilityZones,omitempty" query:"AvailabilityZones,member=AvailabilityZone"`
	BackupRetentionPeriod              *int                              `json:"BackupRetentionPeriod,omitempty"`
	CharacterSetName                   *string                           `json:"CharacterSetName,omitempty"`
	DatabaseName                       *string                           `json:"DatabaseName,omitempty"`
	DBClusterIdentifier                *string                           `json:"DBClusterIdentifier,omitempty"`
	DBClusterParameterGroupName        *string                           `json:"DBClusterParameterGroupName,omitempty"`
	VpcSecurityGroupIds                []string                          `json:"VpcSecurityGroupIds,omitempty" query:"VpcSecurityGroupIds,member=VpcSecurityGroupId"`
	DBSubnetGroupName                  *string                           `json:"DBSubnetGroupName,omitempty"`
	Engine                             *string                           `json:"Engine,omitempty"`
	EngineVersion                      *string                           `json:"EngineVersion,omitempty"`
	Port                               *int                              `json:"Port,omitempty"`
	MasterUsername                     *string                           `json:"MasterUsername,omitempty"`
	MasterUserPassword                 *string                           `json:"MasterUserPassword,omitempty"`
	OptionGroupName                    *string                           `json:"OptionGroupName,omitempty"`
	PreferredBackupWindow              *string                           `json:"PreferredBackupWindow,omitempty"`
	PreferredMaintenanceWindow         *string                           `json:"PreferredMaintenanceWindow,omitempty"`
	ReplicationSourceIdentifier        *string                           `json:"ReplicationSourceIdentifier,omitempty"`
	Tags                               []Tag                             `json:"Tags,omitempty" query:"Tags,member=Tag"`
	StorageEncrypted                   *bool                             `json:"StorageEncrypted,omitempty"`
	KmsKeyId                           *string                           `json:"KmsKeyId,omitempty"`
	PreSignedUrl                       *string                           `json:"PreSignedUrl,omitempty"`
	EnableIAMDatabaseAuthentication    *bool                             `json:"EnableIAMDatabaseAuthentication,omitempty"`
	BacktrackWindow                    *int64                            `json:"BacktrackWindow,omitempty"`
	EnableCloudwatchLogsExports        []string                          `json:"EnableCloudwatchLogsExports,omitempty"`
	EngineMode                         *string                           `json:"EngineMode,omitempty"`
	ScalingConfiguration               *ScalingConfiguration             `json:"ScalingConfiguration,omitempty"`
	RdsCustomClusterConfiguration      *RdsCustomClusterConfiguration    `json:"RdsCustomClusterConfiguration,omitempty"`
	DBClusterInstanceClass             *string                           `json:"DBClusterInstanceClass,omitempty"`
	AllocatedStorage                   *int                              `json:"AllocatedStorage,omitempty"`
	StorageType                        *string                           `json:"StorageType,omitempty"`
	Iops                               *int                              `json:"Iops,omitempty"`
	PubliclyAccessible                 *bool                             `json:"PubliclyAccessible,omitempty"`
	AutoMinorVersionUpgrade            *bool                             `json:"AutoMinorVersionUpgrade,omitempty"`
	DeletionProtection                 *bool                             `json:"DeletionProtection,omitempty"`
	GlobalClusterIdentifier            *string                           `json:"GlobalClusterIdentifier,omitempty"`
	EnableHttpEndpoint                 *bool                             `json:"EnableHttpEndpoint,omitempty"`
	CopyTagsToSnapshot                 *bool                             `json:"CopyTagsToSnapshot,omitempty"`
	Domain                             *string                           `json:"Domain,omitempty"`
	DomainIAMRoleName                  *string                           `json:"DomainIAMRoleName,omitempty"`
	EnableGlobalWriteForwarding        *bool                             `json:"EnableGlobalWriteForwarding,omitempty"`
	NetworkType                        *string                           `json:"NetworkType,omitempty"`
	ServerlessV2ScalingConfiguration   *ServerlessV2ScalingConfiguration `json:"ServerlessV2ScalingConfiguration,omitempty"`
	MonitoringInterval                 *int                              `json:"MonitoringInterval,omitempty"`
	MonitoringRoleArn                  *string                           `json:"MonitoringRoleArn,omitempty"`
	DatabaseInsightsMode               *string                           `json:"DatabaseInsightsMode,omitempty"`
	EnablePerformanceInsights          *bool                             `json:"EnablePerformanceInsights,omitempty"`
	PerformanceInsightsKMSKeyId        *string                           `json:"PerformanceInsightsKMSKeyId,omitempty"`
	PerformanceInsightsRetentionPeriod *int                              `json:"PerformanceInsightsRetentionPeriod,omitempty"`
	EnableLimitlessDatabase            *bool                             `json:"EnableLimitlessDatabase,omitempty"`
	ClusterScalabilityType             *string                           `json:"ClusterScalabilityType,omitempty"`
	DBSystemId                         *string                           `json:"DBSystemId,omitempty"`
	ManageMasterUserPassword           *bool                             `json:"ManageMasterUserPassword,omitempty"`
	EnableLocalWriteForwarding         *bool                             `json:"EnableLocalWriteForwarding,omitempty"`
	MasterUserSecretKmsKeyId           *string                           `json:"MasterUserSecretKmsKeyId,omitempty"`
	CACertificateIdentifier            *string                           `json:"CACertificateIdentifier,omitempty"`
	EngineLifecycleSupport             *string                           `json:"EngineLifecycleSupport,omitempty"`
	TagSpecifications                  []TagSpecification                `json:"TagSpecifications,omitempty" query:"TagSpecifications,member=item"`
	MasterUserAuthenticationType       *string                           `json:"MasterUserAuthenticationType,omitempty"`
	WithExpressConfiguration           *bool                             `json:"WithExpressConfiguration,omitempty"`
	AssociatedRoles                    []DBClusterAssociatedRole         `json:"AssociatedRoles,omitempty" query:"AssociatedRoles,member=DBClusterAssociatedRole"`
}

type CreateDBClusterParameterGroupMessage struct {
	DBClusterParameterGroupName *string `json:"DBClusterParameterGroupName,omitempty"`
	DBParameterGroupFamily      *string `json:"DBParameterGroupFamily,omitempty"`
	Description                 *string `json:"Description,omitempty"`
	Tags                        []Tag   `json:"Tags,omitempty" query:"Tags,member=Tag"`
}

type CreateDBClusterParameterGroupResult struct {
	DBClusterParameterGroup *DBClusterParameterGroup `json:"DBClusterParameterGroup,omitempty"`
}

type CreateDBClusterResult struct {
	DBCluster *DBCluster `json:"DBCluster,omitempty"`
}

type CreateDBClusterSnapshotMessage struct {
	DBClusterSnapshotIdentifier *string `json:"DBClusterSnapshotIdentifier,omitempty"`
	DBClusterIdentifier         *string `json:"DBClusterIdentifier,omitempty"`
	Tags                        []Tag   `json:"Tags,omitempty" query:"Tags,member=Tag"`
}

type CreateDBClusterSnapshotResult struct {
	DBClusterSnapshot *DBClusterSnapshot `json:"DBClusterSnapshot,omitempty"`
}

type CreateDBInstanceMessage struct {
	DBName                             *string                   `json:"DBName,omitempty"`
	DBInstanceIdentifier               *string                   `json:"DBInstanceIdentifier,omitempty"`
	AllocatedStorage                   *int                      `json:"AllocatedStorage,omitempty"`
	DBInstanceClass                    *string                   `json:"DBInstanceClass,omitempty"`
	Engine                             *string                   `json:"Engine,omitempty"`
	MasterUsername                     *string                   `json:"MasterUsername,omitempty"`
	MasterUserPassword                 *string                   `json:"MasterUserPassword,omitempty"`
	DBSecurityGroups                   []string                  `json:"DBSecurityGroups,omitempty" query:"DBSecurityGroups,member=DBSecurityGroupName"`
	VpcSecurityGroupIds                []string                  `json:"VpcSecurityGroupIds,omitempty" query:"VpcSecurityGroupIds,member=VpcSecurityGroupId"`
	AvailabilityZone                   *string                   `json:"AvailabilityZone,omitempty"`
	DBSubnetGroupName                  *string                   `json:"DBSubnetGroupName,omitempty"`
	PreferredMaintenanceWindow         *string                   `json:"PreferredMaintenanceWindow,omitempty"`
	DBParameterGroupName               *string                   `json:"DBParameterGroupName,omitempty"`
	BackupRetentionPeriod              *int                      `json:"BackupRetentionPeriod,omitempty"`
	PreferredBackupWindow              *string                   `json:"PreferredBackupWindow,omitempty"`
	Port                               *int                      `json:"Port,omitempty"`
	MultiAZ                            *bool                     `json:"MultiAZ,omitempty"`
	EngineVersion                      *string                   `json:"EngineVersion,omitempty"`
	AutoMinorVersionUpgrade            *bool                     `json:"AutoMinorVersionUpgrade,omitempty"`
	LicenseModel                       *string                   `json:"LicenseModel,omitempty"`
	Iops                               *int                      `json:"Iops,omitempty"`
	StorageThroughput                  *int                      `json:"StorageThroughput,omitempty"`
	OptionGroupName                    *string                   `json:"OptionGroupName,omitempty"`
	CharacterSetName                   *string                   `json:"CharacterSetName,omitempty"`
	NcharCharacterSetName              *string                   `json:"NcharCharacterSetName,omitempty"`
	PubliclyAccessible                 *bool                     `json:"PubliclyAccessible,omitempty"`
	Tags                               []Tag                     `json:"Tags,omitempty" query:"Tags,member=Tag"`
	DBClusterIdentifier                *string                   `json:"DBClusterIdentifier,omitempty"`
	StorageType                        *string                   `json:"StorageType,omitempty"`
	TdeCredentialArn                   *string                   `json:"TdeCredentialArn,omitempty"`
	TdeCredentialPassword              *string                   `json:"TdeCredentialPassword,omitempty"`
	StorageEncrypted                   *bool                     `json:"StorageEncrypted,omitempty"`
	KmsKeyId                           *string                   `json:"KmsKeyId,omitempty"`
	Domain                             *string                   `json:"Domain,omitempty"`
	DomainFqdn                         *string                   `json:"DomainFqdn,omitempty"`
	DomainOu                           *string                   `json:"DomainOu,omitempty"`
	DomainAuthSecretArn                *string                   `json:"DomainAuthSecretArn,omitempty"`
	DomainDnsIps                       []string                  `json:"DomainDnsIps,omitempty"`
	CopyTagsToSnapshot                 *bool                     `json:"CopyTagsToSnapshot,omitempty"`
	MonitoringInterval                 *int                      `json:"MonitoringInterval,omitempty"`
	MonitoringRoleArn                  *string                   `json:"MonitoringRoleArn,omitempty"`
	DomainIAMRoleName                  *string                   `json:"DomainIAMRoleName,omitempty"`
	PromotionTier                      *int                      `json:"PromotionTier,omitempty"`
	Timezone                           *string                   `json:"Timezone,omitempty"`
	EnableIAMDatabaseAuthentication    *bool                     `json:"EnableIAMDatabaseAuthentication,omitempty"`
	DatabaseInsightsMode               *string                   `json:"DatabaseInsightsMode,omitempty"`
	EnablePerformanceInsights          *bool                     `json:"EnablePerformanceInsights,omitempty"`
	PerformanceInsightsKMSKeyId        *string                   `json:"PerformanceInsightsKMSKeyId,omitempty"`
	PerformanceInsightsRetentionPeriod *int                      `json:"PerformanceInsightsRetentionPeriod,omitempty"`
	EnableCloudwatchLogsExports        []string                  `json:"EnableCloudwatchLogsExports,omitempty"`
	ProcessorFeatures                  []ProcessorFeature        `json:"ProcessorFeatures,omitempty" query:"ProcessorFeatures,member=ProcessorFeature"`
	DeletionProtection                 *bool                     `json:"DeletionProtection,omitempty"`
	MaxAllocatedStorage                *int                      `json:"MaxAllocatedStorage,omitempty"`
	EnableCustomerOwnedIp              *bool                     `json:"EnableCustomerOwnedIp,omitempty"`
	NetworkType                        *string                   `json:"NetworkType,omitempty"`
	BackupTarget                       *string                   `json:"BackupTarget,omitempty"`
	CustomIamInstanceProfile           *string                   `json:"CustomIamInstanceProfile,omitempty"`
	DBSystemId                         *string                   `json:"DBSystemId,omitempty"`
	CACertificateIdentifier            *string                   `json:"CACertificateIdentifier,omitempty"`
	ManageMasterUserPassword           *bool                     `json:"ManageMasterUserPassword,omitempty"`
	MasterUserSecretKmsKeyId           *string                   `json:"MasterUserSecretKmsKeyId,omitempty"`
	MultiTenant                        *bool                     `json:"MultiTenant,omitempty"`
	DedicatedLogVolume                 *bool                     `json:"DedicatedLogVolume,omitempty"`
	EngineLifecycleSupport             *string                   `json:"EngineLifecycleSupport,omitempty"`
	AdditionalStorageVolumes           []AdditionalStorageVolume `json:"AdditionalStorageVolumes,omitempty"`
	TagSpecifications                  []TagSpecification        `json:"TagSpecifications,omitempty" query:"TagSpecifications,member=item"`
	DBCapacityReservationIdentifier    *string                   `json:"DBCapacityReservationIdentifier,omitempty"`
	MasterUserAuthenticationType       *string                   `json:"MasterUserAuthenticationType,omitempty"`
}

type CreateDBInstanceReadReplicaMessage struct {
	DBInstanceIdentifier               *string                   `json:"DBInstanceIdentifier,omitempty"`
	SourceDBInstanceIdentifier         *string                   `json:"SourceDBInstanceIdentifier,omitempty"`
	DBInstanceClass                    *string                   `json:"DBInstanceClass,omitempty"`
	AvailabilityZone                   *string                   `json:"AvailabilityZone,omitempty"`
	Port                               *int                      `json:"Port,omitempty"`
	MultiAZ                            *bool                     `json:"MultiAZ,omitempty"`
	AutoMinorVersionUpgrade            *bool                     `json:"AutoMinorVersionUpgrade,omitempty"`
	Iops                               *int                      `json:"Iops,omitempty"`
	StorageThroughput                  *int                      `json:"StorageThroughput,omitempty"`
	OptionGroupName                    *string                   `json:"OptionGroupName,omitempty"`
	DBParameterGroupName               *string                   `json:"DBParameterGroupName,omitempty"`
	PubliclyAccessible                 *bool                     `json:"PubliclyAccessible,omitempty"`
	Tags                               []Tag                     `json:"Tags,omitempty" query:"Tags,member=Tag"`
	DBSubnetGroupName                  *string                   `json:"DBSubnetGroupName,omitempty"`
	VpcSecurityGroupIds                []string                  `json:"VpcSecurityGroupIds,omitempty" query:"VpcSecurityGroupIds,member=VpcSecurityGroupId"`
	StorageType                        *string                   `json:"StorageType,omitempty"`
	CopyTagsToSnapshot                 *bool                     `json:"CopyTagsToSnapshot,omitempty"`
	MonitoringInterval                 *int                      `json:"MonitoringInterval,omitempty"`
	MonitoringRoleArn                  *string                   `json:"MonitoringRoleArn,omitempty"`
	KmsKeyId                           *string                   `json:"KmsKeyId,omitempty"`
	PreSignedUrl                       *string                   `json:"PreSignedUrl,omitempty"`
	EnableIAMDatabaseAuthentication    *bool                     `json:"EnableIAMDatabaseAuthentication,omitempty"`
	DatabaseInsightsMode               *string                   `json:"DatabaseInsightsMode,omitempty"`
	EnablePerformanceInsights          *bool                     `json:"EnablePerformanceInsights,omitempty"`
	PerformanceInsightsKMSKeyId        *string                   `json:"PerformanceInsightsKMSKeyId,omitempty"`
	PerformanceInsightsRetentionPeriod *int                      `json:"PerformanceInsightsRetentionPeriod,omitempty"`
	EnableCloudwatchLogsExports        []string                  `json:"EnableCloudwatchLogsExports,omitempty"`
	ProcessorFeatures                  []ProcessorFeature        `json:"ProcessorFeatures,omitempty" query:"ProcessorFeatures,member=ProcessorFeature"`
	UseDefaultProcessorFeatures        *bool                     `json:"UseDefaultProcessorFeatures,omitempty"`
	DeletionProtection                 *bool                     `json:"DeletionProtection,omitempty"`
	Domain                             *string                   `json:"Domain,omitempty"`
	DomainIAMRoleName                  *string                   `json:"DomainIAMRoleName,omitempty"`
	DomainFqdn                         *string                   `json:"DomainFqdn,omitempty"`
	DomainOu                           *string                   `json:"DomainOu,omitempty"`
	DomainAuthSecretArn                *string                   `json:"DomainAuthSecretArn,omitempty"`
	DomainDnsIps                       []string                  `json:"DomainDnsIps,omitempty"`
	ReplicaMode                        *string                   `json:"ReplicaMode,omitempty"`
	EnableCustomerOwnedIp              *bool                     `json:"EnableCustomerOwnedIp,omitempty"`
	NetworkType                        *string                   `json:"NetworkType,omitempty"`
	MaxAllocatedStorage                *int                      `json:"MaxAllocatedStorage,omitempty"`
	BackupTarget                       *string                   `json:"BackupTarget,omitempty"`
	CustomIamInstanceProfile           *string                   `json:"CustomIamInstanceProfile,omitempty"`
	AllocatedStorage                   *int                      `json:"AllocatedStorage,omitempty"`
	SourceDBClusterIdentifier          *string                   `json:"SourceDBClusterIdentifier,omitempty"`
	DedicatedLogVolume                 *bool                     `json:"DedicatedLogVolume,omitempty"`
	UpgradeStorageConfig               *bool                     `json:"UpgradeStorageConfig,omitempty"`
	CACertificateIdentifier            *string                   `json:"CACertificateIdentifier,omitempty"`
	AdditionalStorageVolumes           []AdditionalStorageVolume `json:"AdditionalStorageVolumes,omitempty"`
	TagSpecifications                  []TagSpecification        `json:"TagSpecifications,omitempty" query:"TagSpecifications,member=item"`
	DBCapacityReservationIdentifier    *string                   `json:"DBCapacityReservationIdentifier,omitempty"`
}

type CreateDBInstanceReadReplicaResult struct {
	DBInstance *DBInstance `json:"DBInstance,omitempty"`
}

type CreateDBInstanceResult struct {
	DBInstance *DBInstance `json:"DBInstance,omitempty"`
}

type CreateDBParameterGroupMessage struct {
	DBParameterGroupName   *string `json:"DBParameterGroupName,omitempty"`
	DBParameterGroupFamily *string `json:"DBParameterGroupFamily,omitempty"`
	Description            *string `json:"Description,omitempty"`
	Tags                   []Tag   `json:"Tags,omitempty" query:"Tags,member=Tag"`
}

type CreateDBParameterGroupResult struct {
	DBParameterGroup *DBParameterGroup `json:"DBParameterGroup,omitempty"`
}

type CreateDBSnapshotMessage struct {
	DBSnapshotIdentifier *string `json:"DBSnapshotIdentifier,omitempty"`
	DBInstanceIdentifier *string `json:"DBInstanceIdentifier,omitempty"`
	Tags                 []Tag   `json:"Tags,omitempty" query:"Tags,member=Tag"`
}

type CreateDBSnapshotResult struct {
	DBSnapshot *DBSnapshot `json:"DBSnapshot,omitempty"`
}

type CreateDBSubnetGroupMessage struct {
	DBSubnetGroupName        *string  `json:"DBSubnetGroupName,omitempty"`
	DBSubnetGroupDescription *string  `json:"DBSubnetGroupDescription,omitempty"`
	SubnetIds                []string `json:"SubnetIds,omitempty" query:"SubnetIds,member=SubnetIdentifier"`
	Tags                     []Tag    `json:"Tags,omitempty" query:"Tags,member=Tag"`
}

type CreateDBSubnetGroupResult struct {
	DBSubnetGroup *DBSubnetGroup `json:"DBSubnetGroup,omitempty"`
}

type CreateOptionGroupMessage struct {
	OptionGroupName        *string `json:"OptionGroupName,omitempty"`
	EngineName             *string `json:"EngineName,omitempty"`
	MajorEngineVersion     *string `json:"MajorEngineVersion,omitempty"`
	OptionGroupDescription *string `json:"OptionGroupDescription,omitempty"`
	Tags                   []Tag   `json:"Tags,omitempty" query:"Tags,member=Tag"`
}

type CreateOptionGroupResult struct {
	OptionGroup *OptionGroup `json:"OptionGroup,omitempty"`
}

type CustomDBEngineVersionAMI struct {
	ImageId *string `json:"ImageId,omitempty"`
	Status  *string `json:"Status,omitempty"`
}

type DBCluster struct {
	AllocatedStorage                       *int                                  `json:"AllocatedStorage,omitempty"`
	AvailabilityZones                      []string                              `json:"AvailabilityZones,omitempty" query:"AvailabilityZones,member=AvailabilityZone"`
	BackupRetentionPeriod                  *int                                  `json:"BackupRetentionPeriod,omitempty"`
	CharacterSetName                       *string                               `json:"CharacterSetName,omitempty"`
	DatabaseName                           *string                               `json:"DatabaseName,omitempty"`
	DBClusterIdentifier                    *string                               `json:"DBClusterIdentifier,omitempty"`
	DBClusterParameterGroup                *string                               `json:"DBClusterParameterGroup,omitempty"`
	DBSubnetGroup                          *string                               `json:"DBSubnetGroup,omitempty"`
	Status                                 *string                               `json:"Status,omitempty"`
	PercentProgress                        *string                               `json:"PercentProgress,omitempty"`
	EarliestRestorableTime                 protocol.Time                         `json:"EarliestRestorableTime,omitempty"`
	Endpoint                               *string                               `json:"Endpoint,omitempty"`
	ReaderEndpoint                         *string                               `json:"ReaderEndpoint,omitempty"`
	CustomEndpoints                        []string                              `json:"CustomEndpoints,omitempty"`
	MultiAZ                                *bool                                 `json:"MultiAZ,omitempty"`
	Engine                                 *string                               `json:"Engine,omitempty"`
	EngineVersion                          *string                               `json:"EngineVersion,omitempty"`
	LatestRestorableTime                   protocol.Time                         `json:"LatestRestorableTime,omitempty"`
	Port                                   *int                                  `json:"Port,omitempty"`
	MasterUsername                         *string                               `json:"MasterUsername,omitempty"`
	DBClusterOptionGroupMemberships        []DBClusterOptionGroupStatus          `json:"DBClusterOptionGroupMemberships,omitempty" query:"DBClusterOptionGroupMemberships,member=DBClusterOptionGroup"`
	PreferredBackupWindow                  *string                               `json:"PreferredBackupWindow,omitempty"`
	PreferredMaintenanceWindow             *string                               `json:"PreferredMaintenanceWindow,omitempty"`
	UpgradeRolloutOrder                    *string                               `json:"UpgradeRolloutOrder,omitempty"`
	ReplicationSourceIdentifier            *string                               `json:"ReplicationSourceIdentifier,omitempty"`
	ReadReplicaIdentifiers                 []string                              `json:"ReadReplicaIdentifiers,omitempty" query:"ReadReplicaIdentifiers,member=ReadReplicaIdentifier"`
	StatusInfos                            []DBClusterStatusInfo                 `json:"StatusInfos,omitempty" query:"StatusInfos,member=DBClusterStatusInfo"`
	DBClusterMembers                       []DBClusterMember                     `json:"DBClusterMembers,omitempty" query:"DBClusterMembers,member=DBClusterMember"`
	VpcSecurityGroups                      []VpcSecurityGroupMembership          `json:"VpcSecurityGroups,omitempty" query:"VpcSecurityGroups,member=VpcSecurityGroupMembership"`
	HostedZoneId                           *string                               `json:"HostedZoneId,omitempty"`
	StorageEncrypted                       *bool                                 `json:"StorageEncrypted,omitempty"`
	StorageEncryptionType                  *string                               `json:"StorageEncryptionType,omitempty"`
	KmsKeyId                               *string                               `json:"KmsKeyId,omitempty"`
	DbClusterResourceId                    *string                               `json:"DbClusterResourceId,omitempty"`
	DBClusterArn                           *string                               `json:"DBClusterArn,omitempty"`
	AssociatedRoles                        []DBClusterRole                       `json:"AssociatedRoles,omitempty" query:"AssociatedRoles,member=DBClusterRole"`
	IAMDatabaseAuthenticationEnabled       *bool                                 `json:"IAMDatabaseAuthenticationEnabled,omitempty"`
	CloneGroupId                           *string                               `json:"CloneGroupId,omitempty"`
	ClusterCreateTime                      protocol.Time                         `json:"ClusterCreateTime,omitempty"`
	EarliestBacktrackTime                  protocol.Time                         `json:"EarliestBacktrackTime,omitempty"`
	BacktrackWindow                        *int64                                `json:"BacktrackWindow,omitempty"`
	BacktrackConsumedChangeRecords         *int64                                `json:"BacktrackConsumedChangeRecords,omitempty"`
	EnabledCloudwatchLogsExports           []string                              `json:"EnabledCloudwatchLogsExports,omitempty"`
	Capacity                               *int                                  `json:"Capacity,omitempty"`
	PendingModifiedValues                  *ClusterPendingModifiedValues         `json:"PendingModifiedValues,omitempty"`
	EngineMode                             *string                               `json:"EngineMode,omitempty"`
	ScalingConfigurationInfo               *ScalingConfigurationInfo             `json:"ScalingConfigurationInfo,omitempty"`
	RdsCustomClusterConfiguration          *RdsCustomClusterConfiguration        `json:"RdsCustomClusterConfiguration,omitempty"`
	DBClusterInstanceClass                 *string                               `json:"DBClusterInstanceClass,omitempty"`
	StorageType                            *string                               `json:"StorageType,omitempty"`
	Iops                                   *int                                  `json:"Iops,omitempty"`
	StorageThroughput                      *int                                  `json:"StorageThroughput,omitempty"`
	IOOptimizedNextAllowedModificationTime protocol.Time                         `json:"IOOptimizedNextAllowedModificationTime,omitempty"`
	PubliclyAccessible                     *bool                                 `json:"PubliclyAccessible,omitempty"`
	AutoMinorVersionUpgrade                *bool                                 `json:"AutoMinorVersionUpgrade,omitempty"`
	DeletionProtection                     *bool                                 `json:"DeletionProtection,omitempty"`
	HttpEndpointEnabled                    *bool                                 `json:"HttpEndpointEnabled,omitempty"`
	ActivityStreamMode                     *string                               `json:"ActivityStreamMode,omitempty"`
	ActivityStreamStatus                   *string                               `json:"ActivityStreamStatus,omitempty"`
	ActivityStreamKmsKeyId                 *string                               `json:"ActivityStreamKmsKeyId,omitempty"`
	ActivityStreamKinesisStreamName        *string                               `json:"ActivityStreamKinesisStreamName,omitempty"`
	CopyTagsToSnapshot                     *bool                                 `json:"CopyTagsToSnapshot,omitempty"`
	CrossAccountClone                      *bool                                 `json:"CrossAccountClone,omitempty"`
	DomainMemberships                      []DomainMembership                    `json:"DomainMemberships,omitempty" query:"DomainMemberships,member=DomainMembership"`
	TagList                                []Tag                                 `json:"TagList,omitempty" query:"TagList,member=Tag"`
	GlobalClusterIdentifier                *string                               `json:"GlobalClusterIdentifier,omitempty"`
	GlobalWriteForwardingStatus            *string                               `json:"GlobalWriteForwardingStatus,omitempty"`
	GlobalWriteForwardingRequested         *bool                                 `json:"GlobalWriteForwardingRequested,omitempty"`
	NetworkType                            *string                               `json:"NetworkType,omitempty"`
	AutomaticRestartTime                   protocol.Time                         `json:"AutomaticRestartTime,omitempty"`
	ServerlessV2ScalingConfiguration       *ServerlessV2ScalingConfigurationInfo `json:"ServerlessV2ScalingConfiguration,omitempty"`
	ServerlessV2PlatformVersion            *string                               `json:"ServerlessV2PlatformVersion,omitempty"`
	MonitoringInterval                     *int                                  `json:"MonitoringInterval,omitempty"`
	MonitoringRoleArn                      *string                               `json:"MonitoringRoleArn,omitempty"`
	DatabaseInsightsMode                   *string                               `json:"DatabaseInsightsMode,omitempty"`
	PerformanceInsightsEnabled             *bool                                 `json:"PerformanceInsightsEnabled,omitempty"`
	PerformanceInsightsKMSKeyId            *string                               `json:"PerformanceInsightsKMSKeyId,omitempty"`
	PerformanceInsightsRetentionPeriod     *int                                  `json:"PerformanceInsightsRetentionPeriod,omitempty"`
	DBSystemId                             *string                               `json:"DBSystemId,omitempty"`
	MasterUserSecret                       *MasterUserSecret                     `json:"MasterUserSecret,omitempty"`
	LocalWriteForwardingStatus             *string                               `json:"LocalWriteForwardingStatus,omitempty"`
	AwsBackupRecoveryPointArn              *string                               `json:"AwsBackupRecoveryPointArn,omitempty"`
	LimitlessDatabase                      *LimitlessDatabase                    `json:"LimitlessDatabase,omitempty"`
	ClusterScalabilityType                 *string                               `json:"ClusterScalabilityType,omitempty"`
	CertificateDetails                     *CertificateDetails                   `json:"CertificateDetails,omitempty"`
	EngineLifecycleSupport                 *string                               `json:"EngineLifecycleSupport,omitempty"`
	VPCNetworkingEnabled                   *bool                                 `json:"VPCNetworkingEnabled,omitempty"`
	InternetAccessGatewayEnabled           *bool                                 `json:"InternetAccessGatewayEnabled,omitempty"`
}

type DBClusterAssociatedRole struct {
	RoleArn     *string `json:"RoleArn,omitempty"`
	FeatureName *string `json:"FeatureName,omitempty"`
}

type DBClusterMember struct {
	DBInstanceIdentifier          *string `json:"DBInstanceIdentifier,omitempty"`
	IsClusterWriter               *bool   `json:"IsClusterWriter,omitempty"`
	DBClusterParameterGroupStatus *string `json:"DBClusterParameterGroupStatus,omitempty"`
	PromotionTier                 *int    `json:"PromotionTier,omitempty"`
}

type DBClusterMessage struct {
	Marker     *string     `json:"Marker,omitempty"`
	DBClusters []DBCluster `json:"DBClusters,omitempty" query:"DBClusters,member=DBCluster"`
}

type DBClusterOptionGroupStatus struct {
	DBClusterOptionGroupName *string `json:"DBClusterOptionGroupName,omitempty"`
	Status                   *string `json:"Status,omitempty"`
}

type DBClusterParameterGroup struct {
	DBClusterParameterGroupName *string `json:"DBClusterParameterGroupName,omitempty"`
	DBParameterGroupFamily      *string `json:"DBParameterGroupFamily,omitempty"`
	Description                 *string `json:"Description,omitempty"`
	DBClusterParameterGroupArn  *string `json:"DBClusterParameterGroupArn,omitempty"`
}

type DBClusterParameterGroupDetails struct {
	Parameters []Parameter `json:"Parameters,omitempty" query:"Parameters,member=Parameter"`
	Marker     *string     `json:"Marker,omitempty"`
}

type DBClusterParameterGroupNameMessage struct {
	DBClusterParameterGroupName *string `json:"DBClusterParameterGroupName,omitempty"`
}

type DBClusterParameterGroupsMessage struct {
	Marker                   *string                   `json:"Marker,omitempty"`
	DBClusterParameterGroups []DBClusterParameterGroup `json:"DBClusterParameterGroups,omitempty" query:"DBClusterParameterGroups,member=DBClusterParameterGroup"`
}

type DBClusterRole struct {
	RoleArn     *string `json:"RoleArn,omitempty"`
	Status      *string `json:"Status,omitempty"`
	FeatureName *string `json:"FeatureName,omitempty"`
}

type DBClusterSnapshot struct {
	AvailabilityZones                []string      `json:"AvailabilityZones,omitempty" query:"AvailabilityZones,member=AvailabilityZone"`
	DBClusterSnapshotIdentifier      *string       `json:"DBClusterSnapshotIdentifier,omitempty"`
	DBClusterIdentifier              *string       `json:"DBClusterIdentifier,omitempty"`
	SnapshotCreateTime               protocol.Time `json:"SnapshotCreateTime,omitempty"`
	Engine                           *string       `json:"Engine,omitempty"`
	EngineMode                       *string       `json:"EngineMode,omitempty"`
	AllocatedStorage                 *int          `json:"AllocatedStorage,omitempty"`
	Status                           *string       `json:"Status,omitempty"`
	Port                             *int          `json:"Port,omitempty"`
	VpcId                            *string       `json:"VpcId,omitempty"`
	ClusterCreateTime                protocol.Time `json:"ClusterCreateTime,omitempty"`
	MasterUsername                   *string       `json:"MasterUsername,omitempty"`
	EngineVersion                    *string       `json:"EngineVersion,omitempty"`
	LicenseModel                     *string       `json:"LicenseModel,omitempty"`
	SnapshotType                     *string       `json:"SnapshotType,omitempty"`
	PercentProgress                  *int          `json:"PercentProgress,omitempty"`
	StorageEncrypted                 *bool         `json:"StorageEncrypted,omitempty"`
	StorageEncryptionType            *string       `json:"StorageEncryptionType,omitempty"`
	BackupRetentionPeriod            *int          `json:"BackupRetentionPeriod,omitempty"`
	PreferredBackupWindow            *string       `json:"PreferredBackupWindow,omitempty"`
	KmsKeyId                         *string       `json:"KmsKeyId,omitempty"`
	DBClusterSnapshotArn             *string       `json:"DBClusterSnapshotArn,omitempty"`
	SourceDBClusterSnapshotArn       *string       `json:"SourceDBClusterSnapshotArn,omitempty"`
	IAMDatabaseAuthenticationEnabled *bool         `json:"IAMDatabaseAuthenticationEnabled,omitempty"`
	TagList                          []Tag         `json:"TagList,omitempty" query:"TagList,member=Tag"`
	StorageType                      *string       `json:"StorageType,omitempty"`
	StorageThroughput                *int          `json:"StorageThroughput,omitempty"`
	DbClusterResourceId              *string       `json:"DbClusterResourceId,omitempty"`
	DBSystemId                       *string       `json:"DBSystemId,omitempty"`
}

type DBClusterSnapshotMessage struct {
	Marker             *string             `json:"Marker,omitempty"`
	DBClusterSnapshots []DBClusterSnapshot `json:"DBClusterSnapshots,omitempty" query:"DBClusterSnapshots,member=DBClusterSnapshot"`
}

type DBClusterStatusInfo struct {
	StatusType *string `json:"StatusType,omitempty"`
	Normal     *bool   `json:"Normal,omitempty"`
	Status     *string `json:"Status,omitempty"`
	Message    *string `json:"Message,omitempty"`
}

type DBEngineVersion struct {
	Engine                                    *string                      `json:"Engine,omitempty"`
	MajorEngineVersion                        *string                      `json:"MajorEngineVersion,omitempty"`
	EngineVersion                             *string                      `json:"EngineVersion,omitempty"`
	DatabaseInstallationFilesS3BucketName     *string                      `json:"DatabaseInstallationFilesS3BucketName,omitempty"`
	DatabaseInstallationFilesS3Prefix         *string                      `json:"DatabaseInstallationFilesS3Prefix,omitempty"`
	DatabaseInstallationFiles                 []string                     `json:"DatabaseInstallationFiles,omitempty"`
	CustomDBEngineVersionManifest             *string                      `json:"CustomDBEngineVersionManifest,omitempty"`
	DBParameterGroupFamily                    *string                      `json:"DBParameterGroupFamily,omitempty"`
	DBEngineDescription                       *string                      `json:"DBEngineDescription,omitempty"`
	DBEngineVersionArn                        *string                      `json:"DBEngineVersionArn,omitempty"`
	DBEngineVersionDescription                *string                      `json:"DBEngineVersionDescription,omitempty"`
	DefaultCharacterSet                       *CharacterSet                `json:"DefaultCharacterSet,omitempty"`
	FailureReason                             *string                      `json:"FailureReason,omitempty"`
	Image                                     *CustomDBEngineVersionAMI    `json:"Image,omitempty"`
	DBEngineMediaType                         *string                      `json:"DBEngineMediaType,omitempty"`
	KMSKeyId                                  *string                      `json:"KMSKeyId,omitempty"`
	CreateTime                                protocol.Time                `json:"CreateTime,omitempty"`
	SupportedCharacterSets                    []CharacterSet               `json:"SupportedCharacterSets,omitempty" query:"SupportedCharacterSets,member=CharacterSet"`
	SupportedNcharCharacterSets               []CharacterSet               `json:"SupportedNcharCharacterSets,omitempty" query:"SupportedNcharCharacterSets,member=CharacterSet"`
	ValidUpgradeTarget                        []UpgradeTarget              `json:"ValidUpgradeTarget,omitempty" query:"ValidUpgradeTarget,member=UpgradeTarget"`
	SupportedTimezones                        []Timezone                   `json:"SupportedTimezones,omitempty" query:"SupportedTimezones,member=Timezone"`
	ExportableLogTypes                        []string                     `json:"ExportableLogTypes,omitempty"`
	SupportsLogExportsToCloudwatchLogs        *bool                        `json:"SupportsLogExportsToCloudwatchLogs,omitempty"`
	SupportsReadReplica                       *bool                        `json:"SupportsReadReplica,omitempty"`
	SupportedEngineModes                      []string                     `json:"SupportedEngineModes,omitempty"`
	SupportedFeatureNames                     []string                     `json:"SupportedFeatureNames,omitempty"`
	Status                                    *string                      `json:"Status,omitempty"`
	SupportsParallelQuery                     *bool                        `json:"SupportsParallelQuery,omitempty"`
	SupportsGlobalDatabases                   *bool                        `json:"SupportsGlobalDatabases,omitempty"`
	TagList                                   []Tag                        `json:"TagList,omitempty" query:"TagList,member=Tag"`
	SupportsBabelfish                         *bool                        `json:"SupportsBabelfish,omitempty"`
	SupportsLimitlessDatabase                 *bool                        `json:"SupportsLimitlessDatabase,omitempty"`
	SupportsCertificateRotationWithoutRestart *bool                        `json:"SupportsCertificateRotationWithoutRestart,omitempty"`
	SupportedCACertificateIdentifiers         []string                     `json:"SupportedCACertificateIdentifiers,omitempty"`
	SupportsLocalWriteForwarding              *bool                        `json:"SupportsLocalWriteForwarding,omitempty"`
	SupportsIntegrations                      *bool                        `json:"SupportsIntegrations,omitempty"`
	ServerlessV2FeaturesSupport               *ServerlessV2FeaturesSupport `json:"ServerlessV2FeaturesSupport,omitempty"`
}

type DBEngineVersionMessage struct {
	Marker           *string           `json:"Marker,omitempty"`
	DBEngineVersions []DBEngineVersion `json:"DBEngineVersions,omitempty" query:"DBEngineVersions,member=DBEngineVersion"`
}

type DBInstance struct {
	DBInstanceIdentifier                          *string                                 `json:"DBInstanceIdentifier,omitempty"`
	DBInstanceClass                               *string                                 `json:"DBInstanceClass,omitempty"`
	Engine                                        *string                                 `json:"Engine,omitempty"`
	DBInstanceStatus                              *string                                 `json:"DBInstanceStatus,omitempty"`
	MasterUsername                                *string                                 `json:"MasterUsername,omitempty"`
	DBName                                        *string                                 `json:"DBName,omitempty"`
	Endpoint                                      *Endpoint                               `json:"Endpoint,omitempty"`
	AllocatedStorage                              *int                                    `json:"AllocatedStorage,omitempty"`
	InstanceCreateTime                            protocol.Time                           `json:"InstanceCreateTime,omitempty"`
	PreferredBackupWindow                         *string                                 `json:"PreferredBackupWindow,omitempty"`
	BackupRetentionPeriod                         *int                                    `json:"BackupRetentionPeriod,omitempty"`
	DBSecurityGroups                              []DBSecurityGroupMembership             `json:"DBSecurityGroups,omitempty" query:"DBSecurityGroups,member=DBSecurityGroup"`
	VpcSecurityGroups                             []VpcSecurityGroupMembership            `json:"VpcSecurityGroups,omitempty" query:"VpcSecurityGroups,member=VpcSecurityGroupMembership"`
	DBParameterGroups                             []DBParameterGroupStatus                `json:"DBParameterGroups,omitempty" query:"DBParameterGroups,member=DBParameterGroup"`
	AvailabilityZone                              *string                                 `json:"AvailabilityZone,omitempty"`
	DBSubnetGroup                                 *DBSubnetGroup                          `json:"DBSubnetGroup,omitempty"`
	PreferredMaintenanceWindow                    *string                                 `json:"PreferredMaintenanceWindow,omitempty"`
	UpgradeRolloutOrder                           *string                                 `json:"UpgradeRolloutOrder,omitempty"`
	PendingModifiedValues                         *PendingModifiedValues                  `json:"PendingModifiedValues,omitempty"`
	LatestRestorableTime                          protocol.Time                           `json:"LatestRestorableTime,omitempty"`
	MultiAZ                                       *bool                                   `json:"MultiAZ,omitempty"`
	EngineVersion                                 *string                                 `json:"EngineVersion,omitempty"`
	AutoMinorVersionUpgrade                       *bool                                   `json:"AutoMinorVersionUpgrade,omitempty"`
	ReadReplicaSourceDBInstanceIdentifier         *string                                 `json:"ReadReplicaSourceDBInstanceIdentifier,omitempty"`
	ReadReplicaDBInstanceIdentifiers              []string                                `json:"ReadReplicaDBInstanceIdentifiers,omitempty" query:"ReadReplicaDBInstanceIdentifiers,member=ReadReplicaDBInstanceIdentifier"`
	ReadReplicaDBClusterIdentifiers               []string                                `json:"ReadReplicaDBClusterIdentifiers,omitempty" query:"ReadReplicaDBClusterIdentifiers,member=ReadReplicaDBClusterIdentifier"`
	ReplicaMode                                   *string                                 `json:"ReplicaMode,omitempty"`
	LicenseModel                                  *string                                 `json:"LicenseModel,omitempty"`
	Iops                                          *int                                    `json:"Iops,omitempty"`
	StorageThroughput                             *int                                    `json:"StorageThroughput,omitempty"`
	OptionGroupMemberships                        []OptionGroupMembership                 `json:"OptionGroupMemberships,omitempty" query:"OptionGroupMemberships,member=OptionGroupMembership"`
	CharacterSetName                              *string                                 `json:"CharacterSetName,omitempty"`
	NcharCharacterSetName                         *string                                 `json:"NcharCharacterSetName,omitempty"`
	SecondaryAvailabilityZone                     *string                                 `json:"SecondaryAvailabilityZone,omitempty"`
	PubliclyAccessible                            *bool                                   `json:"PubliclyAccessible,omitempty"`
	StatusInfos                                   []DBInstanceStatusInfo                  `json:"StatusInfos,omitempty" query:"StatusInfos,member=DBInstanceStatusInfo"`
	StorageType                                   *string                                 `json:"StorageType,omitempty"`
	StorageEncryptionType                         *string                                 `json:"StorageEncryptionType,omitempty"`
	TdeCredentialArn                              *string                                 `json:"TdeCredentialArn,omitempty"`
	DbInstancePort                                *int                                    `json:"DbInstancePort,omitempty"`
	DBClusterIdentifier                           *string                                 `json:"DBClusterIdentifier,omitempty"`
	StorageEncrypted                              *bool                                   `json:"StorageEncrypted,omitempty"`
	KmsKeyId                                      *string                                 `json:"KmsKeyId,omitempty"`
	DbiResourceId                                 *string                                 `json:"DbiResourceId,omitempty"`
	CACertificateIdentifier                       *string                                 `json:"CACertificateIdentifier,omitempty"`
	DomainMemberships                             []DomainMembership                      `json:"DomainMemberships,omitempty" query:"DomainMemberships,member=DomainMembership"`
	CopyTagsToSnapshot                            *bool                                   `json:"CopyTagsToSnapshot,omitempty"`
	MonitoringInterval                            *int                                    `json:"MonitoringInterval,omitempty"`
	EnhancedMonitoringResourceArn                 *string                                 `json:"EnhancedMonitoringResourceArn,omitempty"`
	MonitoringRoleArn                             *string                                 `json:"MonitoringRoleArn,omitempty"`
	PromotionTier                                 *int                                    `json:"PromotionTier,omitempty"`
	DBInstanceArn                                 *string                                 `json:"DBInstanceArn,omitempty"`
	Timezone                                      *string                                 `json:"Timezone,omitempty"`
	IAMDatabaseAuthenticationEnabled              *bool                                   `json:"IAMDatabaseAuthenticationEnabled,omitempty"`
	DatabaseInsightsMode                          *string                                 `json:"DatabaseInsightsMode,omitempty"`
	PerformanceInsightsEnabled                    *bool                                   `json:"PerformanceInsightsEnabled,omitempty"`
	PerformanceInsightsKMSKeyId                   *string                                 `json:"PerformanceInsightsKMSKeyId,omitempty"`
	PerformanceInsightsRetentionPeriod            *int                                    `json:"PerformanceInsightsRetentionPeriod,omitempty"`
	EnabledCloudwatchLogsExports                  []string                                `json:"EnabledCloudwatchLogsExports,omitempty"`
	ProcessorFeatures                             []ProcessorFeature                      `json:"ProcessorFeatures,omitempty" query:"ProcessorFeatures,member=ProcessorFeature"`
	DeletionProtection                            *bool                                   `json:"DeletionProtection,omitempty"`
	AssociatedRoles                               []DBInstanceRole                        `json:"AssociatedRoles,omitempty" query:"AssociatedRoles,member=DBInstanceRole"`
	ListenerEndpoint                              *Endpoint                               `json:"ListenerEndpoint,omitempty"`
	MaxAllocatedStorage                           *int                                    `json:"MaxAllocatedStorage,omitempty"`
	TagList                                       []Tag                                   `json:"TagList,omitempty" query:"TagList,member=Tag"`
	AutomationMode                                *string                                 `json:"AutomationMode,omitempty"`
	ResumeFullAutomationModeTime                  protocol.Time                           `json:"ResumeFullAutomationModeTime,omitempty"`
	CustomerOwnedIpEnabled                        *bool                                   `json:"CustomerOwnedIpEnabled,omitempty"`
	NetworkType                                   *string                                 `json:"NetworkType,omitempty"`
	ActivityStreamStatus                          *string                                 `json:"ActivityStreamStatus,omitempty"`
	ActivityStreamKmsKeyId                        *string                                 `json:"ActivityStreamKmsKeyId,omitempty"`
	ActivityStreamKinesisStreamName               *string                                 `json:"ActivityStreamKinesisStreamName,omitempty"`
	ActivityStreamMode                            *string                                 `json:"ActivityStreamMode,omitempty"`
	ActivityStreamEngineNativeAuditFieldsIncluded *bool                                   `json:"ActivityStreamEngineNativeAuditFieldsIncluded,omitempty"`
	AwsBackupRecoveryPointArn                     *string                                 `json:"AwsBackupRecoveryPointArn,omitempty"`
	DBInstanceAutomatedBackupsReplications        []DBInstanceAutomatedBackupsReplication `json:"DBInstanceAutomatedBackupsReplications,omitempty" query:"DBInstanceAutomatedBackupsReplications,member=DBInstanceAutomatedBackupsReplication"`
	BackupTarget                                  *string                                 `json:"BackupTarget,omitempty"`
	AutomaticRestartTime                          protocol.Time                           `json:"AutomaticRestartTime,omitempty"`
	CustomIamInstanceProfile                      *string                                 `json:"CustomIamInstanceProfile,omitempty"`
	ActivityStreamPolicyStatus                    *string                                 `json:"ActivityStreamPolicyStatus,omitempty"`
	CertificateDetails                            *CertificateDetails                     `json:"CertificateDetails,omitempty"`
	DBSystemId                                    *string                                 `json:"DBSystemId,omitempty"`
	MasterUserSecret                              *MasterUserSecret                       `json:"MasterUserSecret,omitempty"`
	ReadReplicaSourceDBClusterIdentifier          *string                                 `json:"ReadReplicaSourceDBClusterIdentifier,omitempty"`
	PercentProgress                               *string                                 `json:"PercentProgress,omitempty"`
	MultiTenant                                   *bool                                   `json:"MultiTenant,omitempty"`
	DedicatedLogVolume                            *bool                                   `json:"DedicatedLogVolume,omitempty"`
	IsStorageConfigUpgradeAvailable               *bool                                   `json:"IsStorageConfigUpgradeAvailable,omitempty"`
	EngineLifecycleSupport                        *string                                 `json:"EngineLifecycleSupport,omitempty"`
	AdditionalStorageVolumes                      []AdditionalStorageVolumeOutput         `json:"AdditionalStorageVolumes,omitempty"`
	StorageVolumeStatus                           *string                                 `json:"StorageVolumeStatus,omitempty"`
	StorageOperationStatus                        *string                                 `json:"StorageOperationStatus,omitempty"`
	StorageOperationPercentProgress               *int                                    `json:"StorageOperationPercentProgress,omitempty"`
	DBCapacityReservationIdentifier               *string                                 `json:"DBCapacityReservationIdentifier,omitempty"`
}

type DBInstanceAutomatedBackupsReplication struct {
	DBInstanceAutomatedBackupsArn *string `json:"DBInstanceAutomatedBackupsArn,omitempty"`
}

type DBInstanceMessage struct {
	Marker      *string      `json:"Marker,omitempty"`
	DBInstances []DBInstance `json:"DBInstances,omitempty" query:"DBInstances,member=DBInstance"`
}

type DBInstanceRole struct {
	RoleArn     *string `json:"RoleArn,omitempty"`
	FeatureName *string `json:"FeatureName,omitempty"`
	Status      *string `json:"Status,omitempty"`
}

type DBInstanceStatusInfo struct {
	StatusType *string `json:"StatusType,omitempty"`
	Normal     *bool   `json:"Normal,omitempty"`
	Status     *string `json:"Status,omitempty"`
	Message    *string `json:"Message,omitempty"`
}

type DBParameterGroup struct {
	DBParameterGroupName   *string `json:"DBParameterGroupName,omitempty"`
	DBParameterGroupFamily *string `json:"DBParameterGroupFamily,omitempty"`
	Description            *string `json:"Description,omitempty"`
	DBParameterGroupArn    *string `json:"DBParameterGroupArn,omitempty"`
}

type DBParameterGroupDetails struct {
	Parameters []Parameter `json:"Parameters,omitempty" query:"Parameters,member=Parameter"`
	Marker     *string     `json:"Marker,omitempty"`
}

type DBParameterGroupNameMessage struct {
	DBParameterGroupName *string `json:"DBParameterGroupName,omitempty"`
}

type DBParameterGroupStatus struct {
	DBParameterGroupName *string `json:"DBParameterGroupName,omitempty"`
	ParameterApplyStatus *string `json:"ParameterApplyStatus,omitempty"`
}

type DBParameterGroupsMessage struct {
	Marker            *string            `json:"Marker,omitempty"`
	DBParameterGroups []DBParameterGroup `json:"DBParameterGroups,omitempty" query:"DBParameterGroups,member=DBParameterGroup"`
}

type DBSecurityGroupMembership struct {
	DBSecurityGroupName *string `json:"DBSecurityGroupName,omitempty"`
	Status              *string `json:"Status,omitempty"`
}

type DBSnapshot struct {
	DBSnapshotIdentifier             *string                   `json:"DBSnapshotIdentifier,omitempty"`
	DBInstanceIdentifier             *string                   `json:"DBInstanceIdentifier,omitempty"`
	SnapshotCreateTime               protocol.Time             `json:"SnapshotCreateTime,omitempty"`
	Engine                           *string                   `json:"Engine,omitempty"`
	AllocatedStorage                 *int                      `json:"AllocatedStorage,omitempty"`
	Status                           *string                   `json:"Status,omitempty"`
	Port                             *int                      `json:"Port,omitempty"`
	AvailabilityZone                 *string                   `json:"AvailabilityZone,omitempty"`
	VpcId                            *string                   `json:"VpcId,omitempty"`
	InstanceCreateTime               protocol.Time             `json:"InstanceCreateTime,omitempty"`
	MasterUsername                   *string                   `json:"MasterUsername,omitempty"`
	EngineVersion                    *string                   `json:"EngineVersion,omitempty"`
	LicenseModel                     *string                   `json:"LicenseModel,omitempty"`
	SnapshotType                     *string                   `json:"SnapshotType,omitempty"`
	Iops                             *int                      `json:"Iops,omitempty"`
	StorageThroughput                *int                      `json:"StorageThroughput,omitempty"`
	OptionGroupName                  *string                   `json:"OptionGroupName,omitempty"`
	PercentProgress                  *int                      `json:"PercentProgress,omitempty"`
	SourceRegion                     *string                   `json:"SourceRegion,omitempty"`
	SourceDBSnapshotIdentifier       *string                   `json:"SourceDBSnapshotIdentifier,omitempty"`
	StorageType                      *string                   `json:"StorageType,omitempty"`
	TdeCredentialArn                 *string                   `json:"TdeCredentialArn,omitempty"`
	Encrypted                        *bool                     `json:"Encrypted,omitempty"`
	StorageEncryptionType            *string                   `json:"StorageEncryptionType,omitempty"`
	BackupRetentionPeriod            *int                      `json:"BackupRetentionPeriod,omitempty"`
	PreferredBackupWindow            *string                   `json:"PreferredBackupWindow,omitempty"`
	KmsKeyId                         *string                   `json:"KmsKeyId,omitempty"`
	DBSnapshotArn                    *string                   `json:"DBSnapshotArn,omitempty"`
	Timezone                         *string                   `json:"Timezone,omitempty"`
	IAMDatabaseAuthenticationEnabled *bool                     `json:"IAMDatabaseAuthenticationEnabled,omitempty"`
	ProcessorFeatures                []ProcessorFeature        `json:"ProcessorFeatures,omitempty" query:"ProcessorFeatures,member=ProcessorFeature"`
	DbiResourceId                    *string                   `json:"DbiResourceId,omitempty"`
	TagList                          []Tag                     `json:"TagList,omitempty" query:"TagList,member=Tag"`
	SnapshotTarget                   *string                   `json:"SnapshotTarget,omitempty"`
	OriginalSnapshotCreateTime       protocol.Time             `json:"OriginalSnapshotCreateTime,omitempty"`
	SnapshotDatabaseTime             protocol.Time             `json:"SnapshotDatabaseTime,omitempty"`
	DBSystemId                       *string                   `json:"DBSystemId,omitempty"`
	MultiTenant                      *bool                     `json:"MultiTenant,omitempty"`
	DedicatedLogVolume               *bool                     `json:"DedicatedLogVolume,omitempty"`
	AdditionalStorageVolumes         []AdditionalStorageVolume `json:"AdditionalStorageVolumes,omitempty"`
	SnapshotAvailabilityZone         *string                   `json:"SnapshotAvailabilityZone,omitempty"`
	FullSnapshotSizeInBytes          *int64                    `json:"FullSnapshotSizeInBytes,omitempty"`
}

type DBSnapshotMessage struct {
	Marker      *string      `json:"Marker,omitempty"`
	DBSnapshots []DBSnapshot `json:"DBSnapshots,omitempty" query:"DBSnapshots,member=DBSnapshot"`
}

type DBSubnetGroup struct {
	DBSubnetGroupName        *string  `json:"DBSubnetGroupName,omitempty"`
	DBSubnetGroupDescription *string  `json:"DBSubnetGroupDescription,omitempty"`
	VpcId                    *string  `json:"VpcId,omitempty"`
	SubnetGroupStatus        *string  `json:"SubnetGroupStatus,omitempty"`
	Subnets                  []Subnet `json:"Subnets,omitempty" query:"Subnets,member=Subnet"`
	DBSubnetGroupArn         *string  `json:"DBSubnetGroupArn,omitempty"`
	SupportedNetworkTypes    []string `json:"SupportedNetworkTypes,omitempty"`
}

type DBSubnetGroupMessage struct {
	Marker         *string         `json:"Marker,omitempty"`
	DBSubnetGroups []DBSubnetGroup `json:"DBSubnetGroups,omitempty" query:"DBSubnetGroups,member=DBSubnetGroup"`
}

type DeleteDBClusterMessage struct {
	DBClusterIdentifier       *string `json:"DBClusterIdentifier,omitempty"`
	SkipFinalSnapshot         *bool   `json:"SkipFinalSnapshot,omitempty"`
	FinalDBSnapshotIdentifier *string `json:"FinalDBSnapshotIdentifier,omitempty"`
	DeleteAutomatedBackups    *bool   `json:"DeleteAutomatedBackups,omitempty"`
}

type DeleteDBClusterParameterGroupMessage struct {
	DBClusterParameterGroupName *string `json:"DBClusterParameterGroupName,omitempty"`
}

type DeleteDBClusterResult struct {
	DBCluster *DBCluster `json:"DBCluster,omitempty"`
}

type DeleteDBClusterSnapshotMessage struct {
	DBClusterSnapshotIdentifier *string `json:"DBClusterSnapshotIdentifier,omitempty"`
}

type DeleteDBClusterSnapshotResult struct {
	DBClusterSnapshot *DBClusterSnapshot `json:"DBClusterSnapshot,omitempty"`
}

type DeleteDBInstanceMessage struct {
	DBInstanceIdentifier      *string `json:"DBInstanceIdentifier,omitempty"`
	SkipFinalSnapshot         *bool   `json:"SkipFinalSnapshot,omitempty"`
	FinalDBSnapshotIdentifier *string `json:"FinalDBSnapshotIdentifier,omitempty"`
	DeleteAutomatedBackups    *bool   `json:"DeleteAutomatedBackups,omitempty"`
}

type DeleteDBInstanceResult struct {
	DBInstance *DBInstance `json:"DBInstance,omitempty"`
}

type DeleteDBParameterGroupMessage struct {
	DBParameterGroupName *string `json:"DBParameterGroupName,omitempty"`
}

type DeleteDBSnapshotMessage struct {
	DBSnapshotIdentifier *string `json:"DBSnapshotIdentifier,omitempty"`
}

type DeleteDBSnapshotResult struct {
	DBSnapshot *DBSnapshot `json:"DBSnapshot,omitempty"`
}

type DeleteDBSubnetGroupMessage struct {
	DBSubnetGroupName *string `json:"DBSubnetGroupName,omitempty"`
}

type DeleteOptionGroupMessage struct {
	OptionGroupName *string `json:"OptionGroupName,omitempty"`
}

type DescribeDBClusterParameterGroupsMessage struct {
	DBClusterParameterGroupName *string  `json:"DBClusterParameterGroupName,omitempty"`
	Filters                     []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
	MaxRecords                  *int     `json:"MaxRecords,omitempty"`
	Marker                      *string  `json:"Marker,omitempty"`
}

type DescribeDBClusterParametersMessage struct {
	DBClusterParameterGroupName *string  `json:"DBClusterParameterGroupName,omitempty"`
	Source                      *string  `json:"Source,omitempty"`
	Filters                     []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
	MaxRecords                  *int     `json:"MaxRecords,omitempty"`
	Marker                      *string  `json:"Marker,omitempty"`
}

type DescribeDBClusterSnapshotsMessage struct {
	DBClusterIdentifier         *string  `json:"DBClusterIdentifier,omitempty"`
	DBClusterSnapshotIdentifier *string  `json:"DBClusterSnapshotIdentifier,omitempty"`
	SnapshotType                *string  `json:"SnapshotType,omitempty"`
	Filters                     []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
	MaxRecords                  *int     `json:"MaxRecords,omitempty"`
	Marker                      *string  `json:"Marker,omitempty"`
	IncludeShared               *bool    `json:"IncludeShared,omitempty"`
	IncludePublic               *bool    `json:"IncludePublic,omitempty"`
	DbClusterResourceId         *string  `json:"DbClusterResourceId,omitempty"`
}

type DescribeDBClustersMessage struct {
	DBClusterIdentifier *string  `json:"DBClusterIdentifier,omitempty"`
	Filters             []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
	MaxRecords          *int     `json:"MaxRecords,omitempty"`
	Marker              *string  `json:"Marker,omitempty"`
	IncludeShared       *bool    `json:"IncludeShared,omitempty"`
}

type DescribeDBEngineVersionsMessage struct {
	Engine                     *string  `json:"Engine,omitempty"`
	EngineVersion              *string  `json:"EngineVersion,omitempty"`
	DBParameterGroupFamily     *string  `json:"DBParameterGroupFamily,omitempty"`
	Filters                    []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
	MaxRecords                 *int     `json:"MaxRecords,omitempty"`
	Marker                     *string  `json:"Marker,omitempty"`
	DefaultOnly                *bool    `json:"DefaultOnly,omitempty"`
	ListSupportedCharacterSets *bool    `json:"ListSupportedCharacterSets,omitempty"`
	ListSupportedTimezones     *bool    `json:"ListSupportedTimezones,omitempty"`
	IncludeAll                 *bool    `json:"IncludeAll,omitempty"`
}

type DescribeDBInstancesMessage struct {
	DBInstanceIdentifier *string  `json:"DBInstanceIdentifier,omitempty"`
	Filters              []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
	MaxRecords           *int     `json:"MaxRecords,omitempty"`
	Marker               *string  `json:"Marker,omitempty"`
}

type DescribeDBParameterGroupsMessage struct {
	DBParameterGroupName *string  `json:"DBParameterGroupName,omitempty"`
	Filters              []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
	MaxRecords           *int     `json:"MaxRecords,omitempty"`
	Marker               *string  `json:"Marker,omitempty"`
}

type DescribeDBParametersMessage struct {
	DBParameterGroupName *string  `json:"DBParameterGroupName,omitempty"`
	Source               *string  `json:"Source,omitempty"`
	Filters              []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
	MaxRecords           *int     `json:"MaxRecords,omitempty"`
	Marker               *string  `json:"Marker,omitempty"`
}

type DescribeDBSnapshotsMessage struct {
	DBInstanceIdentifier *string  `json:"DBInstanceIdentifier,omitempty"`
	DBSnapshotIdentifier *string  `json:"DBSnapshotIdentifier,omitempty"`
	SnapshotType         *string  `json:"SnapshotType,omitempty"`
	Filters              []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
	MaxRecords           *int     `json:"MaxRecords,omitempty"`
	Marker               *string  `json:"Marker,omitempty"`
	IncludeShared        *bool    `json:"IncludeShared,omitempty"`
	IncludePublic        *bool    `json:"IncludePublic,omitempty"`
	DbiResourceId        *string  `json:"DbiResourceId,omitempty"`
}

type DescribeDBSubnetGroupsMessage struct {
	DBSubnetGroupName *string  `json:"DBSubnetGroupName,omitempty"`
	Filters           []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
	MaxRecords        *int     `json:"MaxRecords,omitempty"`
	Marker            *string  `json:"Marker,omitempty"`
}

type DescribeGlobalClustersMessage struct {
	GlobalClusterIdentifier *string  `json:"GlobalClusterIdentifier,omitempty"`
	Filters                 []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
	MaxRecords              *int     `json:"MaxRecords,omitempty"`
	Marker                  *string  `json:"Marker,omitempty"`
}

type DescribeOptionGroupsMessage struct {
	OptionGroupName    *string  `json:"OptionGroupName,omitempty"`
	Filters            []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
	Marker             *string  `json:"Marker,omitempty"`
	MaxRecords         *int     `json:"MaxRecords,omitempty"`
	EngineName         *string  `json:"EngineName,omitempty"`
	MajorEngineVersion *string  `json:"MajorEngineVersion,omitempty"`
}

type DescribePendingMaintenanceActionsMessage struct {
	ResourceIdentifier *string  `json:"ResourceIdentifier,omitempty"`
	Filters            []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
	Marker             *string  `json:"Marker,omitempty"`
	MaxRecords         *int     `json:"MaxRecords,omitempty"`
}

type DomainMembership struct {
	Domain        *string  `json:"Domain,omitempty"`
	Status        *string  `json:"Status,omitempty"`
	FQDN          *string  `json:"FQDN,omitempty"`
	IAMRoleName   *string  `json:"IAMRoleName,omitempty"`
	OU            *string  `json:"OU,omitempty"`
	AuthSecretArn *string  `json:"AuthSecretArn,omitempty"`
	DnsIps        []string `json:"DnsIps,omitempty"`
}

type Endpoint struct {
	Address      *string `json:"Address,omitempty"`
	Port         *int    `json:"Port,omitempty"`
	HostedZoneId *string `json:"HostedZoneId,omitempty"`
}

type FailoverDBClusterMessage struct {
	DBClusterIdentifier        *string `json:"DBClusterIdentifier,omitempty"`
	TargetDBInstanceIdentifier *string `json:"TargetDBInstanceIdentifier,omitempty"`
}

type FailoverDBClusterResult struct {
	DBCluster *DBCluster `json:"DBCluster,omitempty"`
}

type FailoverState struct {
	Status            *string `json:"Status,omitempty"`
	FromDbClusterArn  *string `json:"FromDbClusterArn,omitempty"`
	ToDbClusterArn    *string `json:"ToDbClusterArn,omitempty"`
	IsDataLossAllowed *bool   `json:"IsDataLossAllowed,omitempty"`
}

type Filter struct {
	Name   *string  `json:"Name,omitempty"`
	Values []string `json:"Values,omitempty" query:"Values,member=Value"`
}

type GlobalCluster struct {
	GlobalClusterIdentifier *string               `json:"GlobalClusterIdentifier,omitempty"`
	GlobalClusterResourceId *string               `json:"GlobalClusterResourceId,omitempty"`
	GlobalClusterArn        *string               `json:"GlobalClusterArn,omitempty"`
	Status                  *string               `json:"Status,omitempty"`
	Engine                  *string               `json:"Engine,omitempty"`
	EngineVersion           *string               `json:"EngineVersion,omitempty"`
	EngineLifecycleSupport  *string               `json:"EngineLifecycleSupport,omitempty"`
	DatabaseName            *string               `json:"DatabaseName,omitempty"`
	StorageEncrypted        *bool                 `json:"StorageEncrypted,omitempty"`
	StorageEncryptionType   *string               `json:"StorageEncryptionType,omitempty"`
	DeletionProtection      *bool                 `json:"DeletionProtection,omitempty"`
	GlobalClusterMembers    []GlobalClusterMember `json:"GlobalClusterMembers,omitempty" query:"GlobalClusterMembers,member=GlobalClusterMember"`
	Endpoint                *string               `json:"Endpoint,omitempty"`
	FailoverState           *FailoverState        `json:"FailoverState,omitempty"`
	TagList                 []Tag                 `json:"TagList,omitempty" query:"TagList,member=Tag"`
}

type GlobalClusterMember struct {
	DBClusterArn                *string  `json:"DBClusterArn,omitempty"`
	Readers                     []string `json:"Readers,omitempty"`
	IsWriter                    *bool    `json:"IsWriter,omitempty"`
	GlobalWriteForwardingStatus *string  `json:"GlobalWriteForwardingStatus,omitempty"`
	SynchronizationStatus       *string  `json:"SynchronizationStatus,omitempty"`
}

type GlobalClustersMessage struct {
	Marker         *string         `json:"Marker,omitempty"`
	GlobalClusters []GlobalCluster `json:"GlobalClusters,omitempty" query:"GlobalClusters,member=GlobalClusterMember"`
}

type LimitlessDatabase struct {
	Status         *string  `json:"Status,omitempty"`
	MinRequiredACU *float64 `json:"MinRequiredACU,omitempty"`
}

type ListTagsForResourceMessage struct {
	ResourceName *string  `json:"ResourceName,omitempty"`
	Filters      []Filter `json:"Filters,omitempty" query:"Filters,member=Filter"`
}

type MasterUserSecret struct {
	SecretArn    *string `json:"SecretArn,omitempty"`
	SecretStatus *string `json:"SecretStatus,omitempty"`
	KmsKeyId     *string `json:"KmsKeyId,omitempty"`
}

type ModifyAdditionalStorageVolume struct {
	VolumeName          *string `json:"VolumeName,omitempty"`
	AllocatedStorage    *int    `json:"AllocatedStorage,omitempty"`
	IOPS                *int    `json:"IOPS,omitempty"`
	MaxAllocatedStorage *int    `json:"MaxAllocatedStorage,omitempty"`
	StorageThroughput   *int    `json:"StorageThroughput,omitempty"`
	StorageType         *string `json:"StorageType,omitempty"`
	SetForDelete        *bool   `json:"SetForDelete,omitempty"`
}

type ModifyDBClusterMessage struct {
	DBClusterIdentifier                *string                            `json:"DBClusterIdentifier,omitempty"`
	NewDBClusterIdentifier             *string                            `json:"NewDBClusterIdentifier,omitempty"`
	ApplyImmediately                   *bool                              `json:"ApplyImmediately,omitempty"`
	BackupRetentionPeriod              *int                               `json:"BackupRetentionPeriod,omitempty"`
	DBClusterParameterGroupName        *string                            `json:"DBClusterParameterGroupName,omitempty"`
	VpcSecurityGroupIds                []string                           `json:"VpcSecurityGroupIds,omitempty" query:"VpcSecurityGroupIds,member=VpcSecurityGroupId"`
	Port                               *int                               `json:"Port,omitempty"`
	MasterUserPassword                 *string                            `json:"MasterUserPassword,omitempty"`
	OptionGroupName                    *string                            `json:"OptionGroupName,omitempty"`
	PreferredBackupWindow              *string                            `json:"PreferredBackupWindow,omitempty"`
	PreferredMaintenanceWindow         *string                            `json:"PreferredMaintenanceWindow,omitempty"`
	EnableIAMDatabaseAuthentication    *bool                              `json:"EnableIAMDatabaseAuthentication,omitempty"`
	BacktrackWindow                    *int64                             `json:"BacktrackWindow,omitempty"`
	CloudwatchLogsExportConfiguration  *CloudwatchLogsExportConfiguration `json:"CloudwatchLogsExportConfiguration,omitempty"`
	EngineVersion                      *string                            `json:"EngineVersion,omitempty"`
	AllowMajorVersionUpgrade           *bool                              `json:"AllowMajorVersionUpgrade,omitempty"`
	DBInstanceParameterGroupName       *string                            `json:"DBInstanceParameterGroupName,omitempty"`
	Domain                             *string                            `json:"Domain,omitempty"`
	DomainIAMRoleName                  *string                            `json:"DomainIAMRoleName,omitempty"`
	ScalingConfiguration               *ScalingConfiguration              `json:"ScalingConfiguration,omitempty"`
	DeletionProtection                 *bool                              `json:"DeletionProtection,omitempty"`
	EnableHttpEndpoint                 *bool                              `json:"EnableHttpEndpoint,omitempty"`
	CopyTagsToSnapshot                 *bool                              `json:"CopyTagsToSnapshot,omitempty"`
	EnableGlobalWriteForwarding        *bool                              `json:"EnableGlobalWriteForwarding,omitempty"`
	DBClusterInstanceClass             *string                            `json:"DBClusterInstanceClass,omitempty"`
	AllocatedStorage                   *int                               `json:"AllocatedStorage,omitempty"`
	StorageType                        *string                            `json:"StorageType,omitempty"`
	Iops                               *int                               `json:"Iops,omitempty"`
	AutoMinorVersionUpgrade            *bool                              `json:"AutoMinorVersionUpgrade,omitempty"`
	NetworkType                        *string                            `json:"NetworkType,omitempty"`
	ServerlessV2ScalingConfiguration   *ServerlessV2ScalingConfiguration  `json:"ServerlessV2ScalingConfiguration,omitempty"`
	MonitoringInterval                 *int                               `json:"MonitoringInterval,omitempty"`
	MonitoringRoleArn                  *string                            `json:"MonitoringRoleArn,omitempty"`
	DatabaseInsightsMode               *string                            `json:"DatabaseInsightsMode,omitempty"`
	EnablePerformanceInsights          *bool                              `json:"EnablePerformanceInsights,omitempty"`
	PerformanceInsightsKMSKeyId        *string                            `json:"PerformanceInsightsKMSKeyId,omitempty"`
	PerformanceInsightsRetentionPeriod *int                               `json:"PerformanceInsightsRetentionPeriod,omitempty"`
	ManageMasterUserPassword           *bool                              `json:"ManageMasterUserPassword,omitempty"`
	RotateMasterUserPassword           *bool                              `json:"RotateMasterUserPassword,omitempty"`
	EnableLocalWriteForwarding         *bool                              `json:"EnableLocalWriteForwarding,omitempty"`
	MasterUserSecretKmsKeyId           *string                            `json:"MasterUserSecretKmsKeyId,omitempty"`
	EngineMode                         *string                            `json:"EngineMode,omitempty"`
	AllowEngineModeChange              *bool                              `json:"AllowEngineModeChange,omitempty"`
	AwsBackupRecoveryPointArn          *string                            `json:"AwsBackupRecoveryPointArn,omitempty"`
	EnableLimitlessDatabase            *bool                              `json:"EnableLimitlessDatabase,omitempty"`
	CACertificateIdentifier            *string                            `json:"CACertificateIdentifier,omitempty"`
	MasterUserAuthenticationType       *string                            `json:"MasterUserAuthenticationType,omitempty"`
	EngineLifecycleSupport             *string                            `json:"EngineLifecycleSupport,omitempty"`
}

type ModifyDBClusterParameterGroupMessage struct {
	DBClusterParameterGroupName *string     `json:"DBClusterParameterGroupName,omitempty"`
	Parameters                  []Parameter `json:"Parameters,omitempty" query:"Parameters,member=Parameter"`
}

type ModifyDBClusterResult struct {
	DBCluster *DBCluster `json:"DBCluster,omitempty"`
}

type ModifyDBInstanceMessage struct {
	DBInstanceIdentifier               *string                            `json:"DBInstanceIdentifier,omitempty"`
	AllocatedStorage                   *int                               `json:"AllocatedStorage,omitempty"`
	DBInstanceClass                    *string                            `json:"DBInstanceClass,omitempty"`
	DBSubnetGroupName                  *string                            `json:"DBSubnetGroupName,omitempty"`
	DBSecurityGroups                   []string                           `json:"DBSecurityGroups,omitempty" query:"DBSecurityGroups,member=DBSecurityGroupName"`
	VpcSecurityGroupIds                []string                           `json:"VpcSecurityGroupIds,omitempty" query:"VpcSecurityGroupIds,member=VpcSecurityGroupId"`
	ApplyImmediately                   *bool                              `json:"ApplyImmediately,omitempty"`
	MasterUserPassword                 *string                            `json:"MasterUserPassword,omitempty"`
	DBParameterGroupName               *string                            `json:"DBParameterGroupName,omitempty"`
	BackupRetentionPeriod              *int                               `json:"BackupRetentionPeriod,omitempty"`
	PreferredBackupWindow              *string                            `json:"PreferredBackupWindow,omitempty"`
	PreferredMaintenanceWindow         *string                            `json:"PreferredMaintenanceWindow,omitempty"`
	MultiAZ                            *bool                              `json:"MultiAZ,omitempty"`
	EngineVersion                      *string                            `json:"EngineVersion,omitempty"`
	AllowMajorVersionUpgrade           *bool                              `json:"AllowMajorVersionUpgrade,omitempty"`
	AutoMinorVersionUpgrade            *bool                              `json:"AutoMinorVersionUpgrade,omitempty"`
	LicenseModel                       *string                            `json:"LicenseModel,omitempty"`
	Iops                               *int                               `json:"Iops,omitempty"`
	StorageThroughput                  *int                               `json:"StorageThroughput,omitempty"`
	OptionGroupName                    *string                            `json:"OptionGroupName,omitempty"`
	NewDBInstanceIdentifier            *string                            `json:"NewDBInstanceIdentifier,omitempty"`
	StorageType                        *string                            `json:"StorageType,omitempty"`
	TdeCredentialArn                   *string                            `json:"TdeCredentialArn,omitempty"`
	TdeCredentialPassword              *string                            `json:"TdeCredentialPassword,omitempty"`
	CACertificateIdentifier            *string                            `json:"CACertificateIdentifier,omitempty"`
	Domain                             *string                            `json:"Domain,omitempty"`
	DomainFqdn                         *string                            `json:"DomainFqdn,omitempty"`
	DomainOu                           *string                            `json:"DomainOu,omitempty"`
	DomainAuthSecretArn                *string                            `json:"DomainAuthSecretArn,omitempty"`
	DomainDnsIps                       []string                           `json:"DomainDnsIps,omitempty"`
	DisableDomain                      *bool                              `json:"DisableDomain,omitempty"`
	CopyTagsToSnapshot                 *bool                              `json:"CopyTagsToSnapshot,omitempty"`
	MonitoringInterval                 *int                               `json:"MonitoringInterval,omitempty"`
	DBPortNumber                       *int                               `json:"DBPortNumber,omitempty"`
	PubliclyAccessible                 *bool                              `json:"PubliclyAccessible,omitempty"`
	MonitoringRoleArn                  *string                            `json:"MonitoringRoleArn,omitempty"`
	DomainIAMRoleName                  *string                            `json:"DomainIAMRoleName,omitempty"`
	PromotionTier                      *int                               `json:"PromotionTier,omitempty"`
	EnableIAMDatabaseAuthentication    *bool                              `json:"EnableIAMDatabaseAuthentication,omitempty"`
	DatabaseInsightsMode               *string                            `json:"DatabaseInsightsMode,omitempty"`
	EnablePerformanceInsights          *bool                              `json:"EnablePerformanceInsights,omitempty"`
	PerformanceInsightsKMSKeyId        *string                            `json:"PerformanceInsightsKMSKeyId,omitempty"`
	PerformanceInsightsRetentionPeriod *int                               `json:"PerformanceInsightsRetentionPeriod,omitempty"`
	CloudwatchLogsExportConfiguration  *CloudwatchLogsExportConfiguration `json:"CloudwatchLogsExportConfiguration,omitempty"`
	ProcessorFeatures                  []ProcessorFeature                 `json:"ProcessorFeatures,omitempty" query:"ProcessorFeatures,member=ProcessorFeature"`
	UseDefaultProcessorFeatures        *bool                              `json:"UseDefaultProcessorFeatures,omitempty"`
	DeletionProtection                 *bool                              `json:"DeletionProtection,omitempty"`
	MaxAllocatedStorage                *int                               `json:"MaxAllocatedStorage,omitempty"`
	CertificateRotationRestart         *bool                              `json:"CertificateRotationRestart,omitempty"`
	ReplicaMode                        *string                            `json:"ReplicaMode,omitempty"`
	AutomationMode                     *string                            `json:"AutomationMode,omitempty"`
	ResumeFullAutomationModeMinutes    *int                               `json:"ResumeFullAutomationModeMinutes,omitempty"`
	EnableCustomerOwnedIp              *bool                              `json:"EnableCustomerOwnedIp,omitempty"`
	NetworkType                        *string                            `json:"NetworkType,omitempty"`
	AwsBackupRecoveryPointArn          *string                            `json:"AwsBackupRecoveryPointArn,omitempty"`
	ManageMasterUserPassword           *bool                              `json:"ManageMasterUserPassword,omitempty"`
	RotateMasterUserPassword           *bool                              `json:"RotateMasterUserPassword,omitempty"`
	MasterUserSecretKmsKeyId           *string                            `json:"MasterUserSecretKmsKeyId,omitempty"`
	MultiTenant                        *bool                              `json:"MultiTenant,omitempty"`
	DedicatedLogVolume                 *bool                              `json:"DedicatedLogVolume,omitempty"`
	Engine                             *string                            `json:"Engine,omitempty"`
	AdditionalStorageVolumes           []ModifyAdditionalStorageVolume    `json:"AdditionalStorageVolumes,omitempty"`
	DBCapacityReservationIdentifier    *string                            `json:"DBCapacityReservationIdentifier,omitempty"`
	TagSpecifications                  []TagSpecification                 `json:"TagSpecifications,omitempty" query:"TagSpecifications,member=item"`
	MasterUserAuthenticationType       *string                            `json:"MasterUserAuthenticationType,omitempty"`
	EngineLifecycleSupport             *string                            `json:"EngineLifecycleSupport,omitempty"`
}

type ModifyDBInstanceResult struct {
	DBInstance *DBInstance `json:"DBInstance,omitempty"`
}

type ModifyDBParameterGroupMessage struct {
	DBParameterGroupName *string     `json:"DBParameterGroupName,omitempty"`
	Parameters           []Parameter `json:"Parameters,omitempty" query:"Parameters,member=Parameter"`
}

type ModifyDBSubnetGroupMessage struct {
	DBSubnetGroupName        *string  `json:"DBSubnetGroupName,omitempty"`
	DBSubnetGroupDescription *string  `json:"DBSubnetGroupDescription,omitempty"`
	SubnetIds                []string `json:"SubnetIds,omitempty" query:"SubnetIds,member=SubnetIdentifier"`
}

type ModifyDBSubnetGroupResult struct {
	DBSubnetGroup *DBSubnetGroup `json:"DBSubnetGroup,omitempty"`
}

type ModifyOptionGroupMessage struct {
	OptionGroupName  *string               `json:"OptionGroupName,omitempty"`
	OptionsToInclude []OptionConfiguration `json:"OptionsToInclude,omitempty" query:"OptionsToInclude,member=OptionConfiguration"`
	OptionsToRemove  []string              `json:"OptionsToRemove,omitempty"`
	ApplyImmediately *bool                 `json:"ApplyImmediately,omitempty"`
}

type ModifyOptionGroupResult struct {
	OptionGroup *OptionGroup `json:"OptionGroup,omitempty"`
}

type Option struct {
	OptionName                  *string                      `json:"OptionName,omitempty"`
	OptionDescription           *string                      `json:"OptionDescription,omitempty"`
	Persistent                  *bool                        `json:"Persistent,omitempty"`
	Permanent                   *bool                        `json:"Permanent,omitempty"`
	Port                        *int                         `json:"Port,omitempty"`
	OptionVersion               *string                      `json:"OptionVersion,omitempty"`
	OptionSettings              []OptionSetting              `json:"OptionSettings,omitempty" query:"OptionSettings,member=OptionSetting"`
	DBSecurityGroupMemberships  []DBSecurityGroupMembership  `json:"DBSecurityGroupMemberships,omitempty" query:"DBSecurityGroupMemberships,member=DBSecurityGroup"`
	VpcSecurityGroupMemberships []VpcSecurityGroupMembership `json:"VpcSecurityGroupMemberships,omitempty" query:"VpcSecurityGroupMemberships,member=VpcSecurityGroupMembership"`
}

type OptionConfiguration struct {
	OptionName                  *string         `json:"OptionName,omitempty"`
	Port                        *int            `json:"Port,omitempty"`
	OptionVersion               *string         `json:"OptionVersion,omitempty"`
	DBSecurityGroupMemberships  []string        `json:"DBSecurityGroupMemberships,omitempty" query:"DBSecurityGroupMemberships,member=DBSecurityGroupName"`
	VpcSecurityGroupMemberships []string        `json:"VpcSecurityGroupMemberships,omitempty" query:"VpcSecurityGroupMemberships,member=VpcSecurityGroupId"`
	OptionSettings              []OptionSetting `json:"OptionSettings,omitempty" query:"OptionSettings,member=OptionSetting"`
}

type OptionGroup struct {
	OptionGroupName                       *string       `json:"OptionGroupName,omitempty"`
	OptionGroupDescription                *string       `json:"OptionGroupDescription,omitempty"`
	EngineName                            *string       `json:"EngineName,omitempty"`
	MajorEngineVersion                    *string       `json:"MajorEngineVersion,omitempty"`
	Options                               []Option      `json:"Options,omitempty" query:"Options,member=Option"`
	AllowsVpcAndNonVpcInstanceMemberships *bool         `json:"AllowsVpcAndNonVpcInstanceMemberships,omitempty"`
	VpcId                                 *string       `json:"VpcId,omitempty"`
	OptionGroupArn                        *string       `json:"OptionGroupArn,omitempty"`
	SourceOptionGroup                     *string       `json:"SourceOptionGroup,omitempty"`
	SourceAccountId                       *string       `json:"SourceAccountId,omitempty"`
	CopyTimestamp                         protocol.Time `json:"CopyTimestamp,omitempty"`
	SourceRegion                          *string       `json:"SourceRegion,omitempty"`
}

type OptionGroupMembership struct {
	OptionGroupName *string `json:"OptionGroupName,omitempty"`
	Status          *string `json:"Status,omitempty"`
}

type OptionGroups struct {
	OptionGroupsList []OptionGroup `json:"OptionGroupsList,omitempty" query:"OptionGroupsList,member=OptionGroup"`
	Marker           *string       `json:"Marker,omitempty"`
}

type OptionSetting struct {
	Name          *string `json:"Name,omitempty"`
	Value         *string `json:"Value,omitempty"`
	DefaultValue  *string `json:"DefaultValue,omitempty"`
	Description   *string `json:"Description,omitempty"`
	ApplyType     *string `json:"ApplyType,omitempty"`
	DataType      *string `json:"DataType,omitempty"`
	AllowedValues *string `json:"AllowedValues,omitempty"`
	IsModifiable  *bool   `json:"IsModifiable,omitempty"`
	IsCollection  *bool   `json:"IsCollection,omitempty"`
}

type Outpost struct {
	Arn *string `json:"Arn,omitempty"`
}

type Parameter struct {
	ParameterName        *string  `json:"ParameterName,omitempty"`
	ParameterValue       *string  `json:"ParameterValue,omitempty"`
	Description          *string  `json:"Description,omitempty"`
	Source               *string  `json:"Source,omitempty"`
	ApplyType            *string  `json:"ApplyType,omitempty"`
	DataType             *string  `json:"DataType,omitempty"`
	AllowedValues        *string  `json:"AllowedValues,omitempty"`
	IsModifiable         *bool    `json:"IsModifiable,omitempty"`
	MinimumEngineVersion *string  `json:"MinimumEngineVersion,omitempty"`
	ApplyMethod          *string  `json:"ApplyMethod,omitempty"`
	SupportedEngineModes []string `json:"SupportedEngineModes,omitempty"`
}

type PendingCloudwatchLogsExports struct {
	LogTypesToEnable  []string `json:"LogTypesToEnable,omitempty"`
	LogTypesToDisable []string `json:"LogTypesToDisable,omitempty"`
}

type PendingMaintenanceAction struct {
	Action               *string       `json:"Action,omitempty"`
	AutoAppliedAfterDate protocol.Time `json:"AutoAppliedAfterDate,omitempty"`
	ForcedApplyDate      protocol.Time `json:"ForcedApplyDate,omitempty"`
	OptInStatus          *string       `json:"OptInStatus,omitempty"`
	CurrentApplyDate     protocol.Time `json:"CurrentApplyDate,omitempty"`
	Description          *string       `json:"Description,omitempty"`
}

type PendingMaintenanceActionsMessage struct {
	PendingMaintenanceActions []ResourcePendingMaintenanceActions `json:"PendingMaintenanceActions,omitempty" query:"PendingMaintenanceActions,member=ResourcePendingMaintenanceActions"`
	Marker                    *string                             `json:"Marker,omitempty"`
}

type PendingModifiedValues struct {
	DBInstanceClass                  *string                       `json:"DBInstanceClass,omitempty"`
	AllocatedStorage                 *int                          `json:"AllocatedStorage,omitempty"`
	MasterUserPassword               *string                       `json:"MasterUserPassword,omitempty"`
	Port                             *int                          `json:"Port,omitempty"`
	BackupRetentionPeriod            *int                          `json:"BackupRetentionPeriod,omitempty"`
	MultiAZ                          *bool                         `json:"MultiAZ,omitempty"`
	EngineVersion                    *string                       `json:"EngineVersion,omitempty"`
	LicenseModel                     *string                       `json:"LicenseModel,omitempty"`
	Iops                             *int                          `json:"Iops,omitempty"`
	StorageThroughput                *int                          `json:"StorageThroughput,omitempty"`
	DBInstanceIdentifier             *string                       `json:"DBInstanceIdentifier,omitempty"`
	StorageType                      *string                       `json:"StorageType,omitempty"`
	CACertificateIdentifier          *string                       `json:"CACertificateIdentifier,omitempty"`
	DBSubnetGroupName                *string                       `json:"DBSubnetGroupName,omitempty"`
	PendingCloudwatchLogsExports     *PendingCloudwatchLogsExports `json:"PendingCloudwatchLogsExports,omitempty"`
	ProcessorFeatures                []ProcessorFeature            `json:"ProcessorFeatures,omitempty" query:"ProcessorFeatures,member=ProcessorFeature"`
	AutomationMode                   *string                       `json:"AutomationMode,omitempty"`
	ResumeFullAutomationModeTime     protocol.Time                 `json:"ResumeFullAutomationModeTime,omitempty"`
	MultiTenant                      *bool                         `json:"MultiTenant,omitempty"`
	IAMDatabaseAuthenticationEnabled *bool                         `json:"IAMDatabaseAuthenticationEnabled,omitempty"`
	DedicatedLogVolume               *bool                         `json:"DedicatedLogVolume,omitempty"`
	Engine                           *string                       `json:"Engine,omitempty"`
	AdditionalStorageVolumes         []AdditionalStorageVolume     `json:"AdditionalStorageVolumes,omitempty"`
	DBCapacityReservationIdentifier  *string                       `json:"DBCapacityReservationIdentifier,omitempty"`
}

type ProcessorFeature struct {
	Name  *string `json:"Name,omitempty"`
	Value *string `json:"Value,omitempty"`
}

type RdsCustomClusterConfiguration struct {
	InterconnectSubnetId            *string `json:"InterconnectSubnetId,omitempty"`
	TransitGatewayMulticastDomainId *string `json:"TransitGatewayMulticastDomainId,omitempty"`
	ReplicaMode                     *string `json:"ReplicaMode,omitempty"`
}

type RebootDBInstanceMessage struct {
	DBInstanceIdentifier *string `json:"DBInstanceIdentifier,omitempty"`
	ForceFailover        *bool   `json:"ForceFailover,omitempty"`
}

type RebootDBInstanceResult struct {
	DBInstance *DBInstance `json:"DBInstance,omitempty"`
}

type RemoveTagsFromResourceMessage struct {
	ResourceName *string  `json:"ResourceName,omitempty"`
	TagKeys      []string `json:"TagKeys,omitempty"`
}

type ResetDBClusterParameterGroupMessage struct {
	DBClusterParameterGroupName *string     `json:"DBClusterParameterGroupName,omitempty"`
	ResetAllParameters          *bool       `json:"ResetAllParameters,omitempty"`
	Parameters                  []Parameter `json:"Parameters,omitempty" query:"Parameters,member=Parameter"`
}

type ResetDBParameterGroupMessage struct {
	DBParameterGroupName *string     `json:"DBParameterGroupName,omitempty"`
	ResetAllParameters   *bool       `json:"ResetAllParameters,omitempty"`
	Parameters           []Parameter `json:"Parameters,omitempty" query:"Parameters,member=Parameter"`
}

type ResourcePendingMaintenanceActions struct {
	ResourceIdentifier              *string                    `json:"ResourceIdentifier,omitempty"`
	PendingMaintenanceActionDetails []PendingMaintenanceAction `json:"PendingMaintenanceActionDetails,omitempty" query:"PendingMaintenanceActionDetails,member=PendingMaintenanceAction"`
}

type RestoreDBClusterFromSnapshotMessage struct {
	AvailabilityZones                  []string                          `json:"AvailabilityZones,omitempty" query:"AvailabilityZones,member=AvailabilityZone"`
	DBClusterIdentifier                *string                           `json:"DBClusterIdentifier,omitempty"`
	SnapshotIdentifier                 *string                           `json:"SnapshotIdentifier,omitempty"`
	Engine                             *string                           `json:"Engine,omitempty"`
	EngineVersion                      *string                           `json:"EngineVersion,omitempty"`
	Port                               *int                              `json:"Port,omitempty"`
	DBSubnetGroupName                  *string                           `json:"DBSubnetGroupName,omitempty"`
	DatabaseName                       *string                           `json:"DatabaseName,omitempty"`
	OptionGroupName                    *string                           `json:"OptionGroupName,omitempty"`
	VpcSecurityGroupIds                []string                          `json:"VpcSecurityGroupIds,omitempty" query:"VpcSecurityGroupIds,member=VpcSecurityGroupId"`
	Tags                               []Tag                             `json:"Tags,omitempty" query:"Tags,member=Tag"`
	KmsKeyId                           *string                           `json:"KmsKeyId,omitempty"`
	EnableIAMDatabaseAuthentication    *bool                             `json:"EnableIAMDatabaseAuthentication,omitempty"`
	BacktrackWindow                    *int64                            `json:"BacktrackWindow,omitempty"`
	EnableCloudwatchLogsExports        []string                          `json:"EnableCloudwatchLogsExports,omitempty"`
	EngineMode                         *string                           `json:"EngineMode,omitempty"`
	ScalingConfiguration               *ScalingConfiguration             `json:"ScalingConfiguration,omitempty"`
	DBClusterParameterGroupName        *string                           `json:"DBClusterParameterGroupName,omitempty"`
	DeletionProtection                 *bool                             `json:"DeletionProtection,omitempty"`
	CopyTagsToSnapshot                 *bool                             `json:"CopyTagsToSnapshot,omitempty"`
	Domain                             *string                           `json:"Domain,omitempty"`
	DomainIAMRoleName                  *string                           `json:"DomainIAMRoleName,omitempty"`
	DBClusterInstanceClass             *string                           `json:"DBClusterInstanceClass,omitempty"`
	StorageType                        *string                           `json:"StorageType,omitempty"`
	Iops                               *int                              `json:"Iops,omitempty"`
	PubliclyAccessible                 *bool                             `json:"PubliclyAccessible,omitempty"`
	NetworkType                        *string                           `json:"NetworkType,omitempty"`
	ServerlessV2ScalingConfiguration   *ServerlessV2ScalingConfiguration `json:"ServerlessV2ScalingConfiguration,omitempty"`
	RdsCustomClusterConfiguration      *RdsCustomClusterConfiguration    `json:"RdsCustomClusterConfiguration,omitempty"`
	MonitoringInterval                 *int                              `json:"MonitoringInterval,omitempty"`
	MonitoringRoleArn                  *string                           `json:"MonitoringRoleArn,omitempty"`
	EnablePerformanceInsights          *bool                             `json:"EnablePerformanceInsights,omitempty"`
	PerformanceInsightsKMSKeyId        *string                           `json:"PerformanceInsightsKMSKeyId,omitempty"`
	PerformanceInsightsRetentionPeriod *int                              `json:"PerformanceInsightsRetentionPeriod,omitempty"`
	BackupRetentionPeriod              *int                              `json:"BackupRetentionPeriod,omitempty"`
	PreferredBackupWindow              *string                           `json:"PreferredBackupWindow,omitempty"`
	EngineLifecycleSupport             *string                           `json:"EngineLifecycleSupport,omitempty"`
	TagSpecifications                  []TagSpecification                `json:"TagSpecifications,omitempty" query:"TagSpecifications,member=item"`
	EnableVPCNetworking                *bool                             `json:"EnableVPCNetworking,omitempty"`
	EnableInternetAccessGateway        *bool                             `json:"EnableInternetAccessGateway,omitempty"`
	AssociatedRoles                    []DBClusterAssociatedRole         `json:"AssociatedRoles,omitempty" query:"AssociatedRoles,member=DBClusterAssociatedRole"`
}

type RestoreDBClusterFromSnapshotResult struct {
	DBCluster *DBCluster `json:"DBCluster,omitempty"`
}

type RestoreDBInstanceFromDBSnapshotMessage struct {
	DBInstanceIdentifier            *string                   `json:"DBInstanceIdentifier,omitempty"`
	DBSnapshotIdentifier            *string                   `json:"DBSnapshotIdentifier,omitempty"`
	DBInstanceClass                 *string                   `json:"DBInstanceClass,omitempty"`
	Port                            *int                      `json:"Port,omitempty"`
	AvailabilityZone                *string                   `json:"AvailabilityZone,omitempty"`
	DBSubnetGroupName               *string                   `json:"DBSubnetGroupName,omitempty"`
	MultiAZ                         *bool                     `json:"MultiAZ,omitempty"`
	PubliclyAccessible              *bool                     `json:"PubliclyAccessible,omitempty"`
	AutoMinorVersionUpgrade         *bool                     `json:"AutoMinorVersionUpgrade,omitempty"`
	LicenseModel                    *string                   `json:"LicenseModel,omitempty"`
	DBName                          *string                   `json:"DBName,omitempty"`
	Engine                          *string                   `json:"Engine,omitempty"`
	Iops                            *int                      `json:"Iops,omitempty"`
	StorageThroughput               *int                      `json:"StorageThroughput,omitempty"`
	OptionGroupName                 *string                   `json:"OptionGroupName,omitempty"`
	Tags                            []Tag                     `json:"Tags,omitempty" query:"Tags,member=Tag"`
	StorageType                     *string                   `json:"StorageType,omitempty"`
	TdeCredentialArn                *string                   `json:"TdeCredentialArn,omitempty"`
	TdeCredentialPassword           *string                   `json:"TdeCredentialPassword,omitempty"`
	VpcSecurityGroupIds             []string                  `json:"VpcSecurityGroupIds,omitempty" query:"VpcSecurityGroupIds,member=VpcSecurityGroupId"`
	Domain                          *string                   `json:"Domain,omitempty"`
	DomainFqdn                      *string                   `json:"DomainFqdn,omitempty"`
	DomainOu                        *string                   `json:"DomainOu,omitempty"`
	DomainAuthSecretArn             *string                   `json:"DomainAuthSecretArn,omitempty"`
	DomainDnsIps                    []string                  `json:"DomainDnsIps,omitempty"`
	CopyTagsToSnapshot              *bool                     `json:"CopyTagsToSnapshot,omitempty"`
	DomainIAMRoleName               *string                   `json:"DomainIAMRoleName,omitempty"`
	EnableIAMDatabaseAuthentication *bool                     `json:"EnableIAMDatabaseAuthentication,omitempty"`
	EnableCloudwatchLogsExports     []string                  `json:"EnableCloudwatchLogsExports,omitempty"`
	ProcessorFeatures               []ProcessorFeature        `json:"ProcessorFeatures,omitempty" query:"ProcessorFeatures,member=ProcessorFeature"`
	UseDefaultProcessorFeatures     *bool                     `json:"UseDefaultProcessorFeatures,omitempty"`
	DBParameterGroupName            *string                   `json:"DBParameterGroupName,omitempty"`
	DeletionProtection              *bool                     `json:"DeletionProtection,omitempty"`
	EnableCustomerOwnedIp           *bool                     `json:"EnableCustomerOwnedIp,omitempty"`
	NetworkType                     *string                   `json:"NetworkType,omitempty"`
	BackupTarget                    *string                   `json:"BackupTarget,omitempty"`
	CustomIamInstanceProfile        *string                   `json:"CustomIamInstanceProfile,omitempty"`
	AllocatedStorage                *int                      `json:"AllocatedStorage,omitempty"`
	DBClusterSnapshotIdentifier     *string                   `json:"DBClusterSnapshotIdentifier,omitempty"`
	BackupRetentionPeriod           *int                      `json:"BackupRetentionPeriod,omitempty"`
	PreferredBackupWindow           *string                   `json:"PreferredBackupWindow,omitempty"`
	DBCapacityReservationIdentifier *string                   `json:"DBCapacityReservationIdentifier,omitempty"`
	DedicatedLogVolume              *bool                     `json:"DedicatedLogVolume,omitempty"`
	CACertificateIdentifier         *string                   `json:"CACertificateIdentifier,omitempty"`
	EngineLifecycleSupport          *string                   `json:"EngineLifecycleSupport,omitempty"`
	AdditionalStorageVolumes        []AdditionalStorageVolume `json:"AdditionalStorageVolumes,omitempty"`
	TagSpecifications               []TagSpecification        `json:"TagSpecifications,omitempty" query:"TagSpecifications,member=item"`
	ManageMasterUserPassword        *bool                     `json:"ManageMasterUserPassword,omitempty"`
	MasterUserSecretKmsKeyId        *string                   `json:"MasterUserSecretKmsKeyId,omitempty"`
}

type RestoreDBInstanceFromDBSnapshotResult struct {
	DBInstance *DBInstance `json:"DBInstance,omitempty"`
}

type ScalingConfiguration struct {
	MinCapacity           *int    `json:"MinCapacity,omitempty"`
	MaxCapacity           *int    `json:"MaxCapacity,omitempty"`
	AutoPause             *bool   `json:"AutoPause,omitempty"`
	SecondsUntilAutoPause *int    `json:"SecondsUntilAutoPause,omitempty"`
	TimeoutAction         *string `json:"TimeoutAction,omitempty"`
	SecondsBeforeTimeout  *int    `json:"SecondsBeforeTimeout,omitempty"`
}

type ScalingConfigurationInfo struct {
	MinCapacity           *int    `json:"MinCapacity,omitempty"`
	MaxCapacity           *int    `json:"MaxCapacity,omitempty"`
	AutoPause             *bool   `json:"AutoPause,omitempty"`
	SecondsUntilAutoPause *int    `json:"SecondsUntilAutoPause,omitempty"`
	TimeoutAction         *string `json:"TimeoutAction,omitempty"`
	SecondsBeforeTimeout  *int    `json:"SecondsBeforeTimeout,omitempty"`
}

type ServerlessV2FeaturesSupport struct {
	MinCapacity *float64 `json:"MinCapacity,omitempty"`
	MaxCapacity *float64 `json:"MaxCapacity,omitempty"`
}

type ServerlessV2ScalingConfiguration struct {
	MinCapacity           *float64 `json:"MinCapacity,omitempty"`
	MaxCapacity           *float64 `json:"MaxCapacity,omitempty"`
	SecondsUntilAutoPause *int     `json:"SecondsUntilAutoPause,omitempty"`
}

type ServerlessV2ScalingConfigurationInfo struct {
	MinCapacity           *float64 `json:"MinCapacity,omitempty"`
	MaxCapacity           *float64 `json:"MaxCapacity,omitempty"`
	SecondsUntilAutoPause *int     `json:"SecondsUntilAutoPause,omitempty"`
}

type StartDBInstanceMessage struct {
	DBInstanceIdentifier            *string `json:"DBInstanceIdentifier,omitempty"`
	DBCapacityReservationIdentifier *string `json:"DBCapacityReservationIdentifier,omitempty"`
}

type StartDBInstanceResult struct {
	DBInstance *DBInstance `json:"DBInstance,omitempty"`
}

type StopDBInstanceMessage struct {
	DBInstanceIdentifier            *string `json:"DBInstanceIdentifier,omitempty"`
	DBSnapshotIdentifier            *string `json:"DBSnapshotIdentifier,omitempty"`
	DetachFromDBCapacityReservation *bool   `json:"DetachFromDBCapacityReservation,omitempty"`
}

type StopDBInstanceResult struct {
	DBInstance *DBInstance `json:"DBInstance,omitempty"`
}

type Subnet struct {
	SubnetIdentifier       *string           `json:"SubnetIdentifier,omitempty"`
	SubnetAvailabilityZone *AvailabilityZone `json:"SubnetAvailabilityZone,omitempty"`
	SubnetOutpost          *Outpost          `json:"SubnetOutpost,omitempty"`
	SubnetStatus           *string           `json:"SubnetStatus,omitempty"`
}

type Tag struct {
	Key   *string `json:"Key,omitempty"`
	Value *string `json:"Value,omitempty"`
}

type TagListMessage struct {
	TagList []Tag `json:"TagList,omitempty" query:"TagList,member=Tag"`
}

type TagSpecification struct {
	ResourceType *string `json:"ResourceType,omitempty"`
	Tags         []Tag   `json:"Tags,omitempty" query:"Tags,member=Tag"`
}

type Timezone struct {
	TimezoneName *string `json:"TimezoneName,omitempty"`
}

type UpgradeTarget struct {
	Engine                       *string  `json:"Engine,omitempty"`
	EngineVersion                *string  `json:"EngineVersion,omitempty"`
	Description                  *string  `json:"Description,omitempty"`
	AutoUpgrade                  *bool    `json:"AutoUpgrade,omitempty"`
	IsMajorVersionUpgrade        *bool    `json:"IsMajorVersionUpgrade,omitempty"`
	SupportedEngineModes         []string `json:"SupportedEngineModes,omitempty"`
	SupportsParallelQuery        *bool    `json:"SupportsParallelQuery,omitempty"`
	SupportsGlobalDatabases      *bool    `json:"SupportsGlobalDatabases,omitempty"`
	SupportsBabelfish            *bool    `json:"SupportsBabelfish,omitempty"`
	SupportsLimitlessDatabase    *bool    `json:"SupportsLimitlessDatabase,omitempty"`
	SupportsLocalWriteForwarding *bool    `json:"SupportsLocalWriteForwarding,omitempty"`
	SupportsIntegrations         *bool    `json:"SupportsIntegrations,omitempty"`
}

type VpcSecurityGroupMembership struct {
	VpcSecurityGroupId *string `json:"VpcSecurityGroupId,omitempty"`
	Status             *string `json:"Status,omitempty"`
}

func (s *Service) register() {
	register[AddTagsToResourceMessage, struct{}](s, "AddTagsToResource")
	register[CopyDBClusterSnapshotMessage, CopyDBClusterSnapshotResult](s, "CopyDBClusterSnapshot")
	register[CopyDBSnapshotMessage, CopyDBSnapshotResult](s, "CopyDBSnapshot")
	register[CreateDBClusterMessage, CreateDBClusterResult](s, "CreateDBCluster")
	register[CreateDBClusterParameterGroupMessage, CreateDBClusterParameterGroupResult](s, "CreateDBClusterParameterGroup")
	register[CreateDBClusterSnapshotMessage, CreateDBClusterSnapshotResult](s, "CreateDBClusterSnapshot")
	register[CreateDBInstanceMessage, CreateDBInstanceResult](s, "CreateDBInstance")
	register[CreateDBInstanceReadReplicaMessage, CreateDBInstanceReadReplicaResult](s, "CreateDBInstanceReadReplica")
	register[CreateDBParameterGroupMessage, CreateDBParameterGroupResult](s, "CreateDBParameterGroup")
	register[CreateDBSnapshotMessage, CreateDBSnapshotResult](s, "CreateDBSnapshot")
	register[CreateDBSubnetGroupMessage, CreateDBSubnetGroupResult](s, "CreateDBSubnetGroup")
	register[CreateOptionGroupMessage, CreateOptionGroupResult](s, "CreateOptionGroup")
	register[DeleteDBClusterMessage, DeleteDBClusterResult](s, "DeleteDBCluster")
	register[DeleteDBClusterParameterGroupMessage, struct{}](s, "DeleteDBClusterParameterGroup")
	register[DeleteDBClusterSnapshotMessage, DeleteDBClusterSnapshotResult](s, "DeleteDBClusterSnapshot")
	register[DeleteDBInstanceMessage, DeleteDBInstanceResult](s, "DeleteDBInstance")
	register[DeleteDBParameterGroupMessage, struct{}](s, "DeleteDBParameterGroup")
	register[DeleteDBSnapshotMessage, DeleteDBSnapshotResult](s, "DeleteDBSnapshot")
	register[DeleteDBSubnetGroupMessage, struct{}](s, "DeleteDBSubnetGroup")
	register[DeleteOptionGroupMessage, struct{}](s, "DeleteOptionGroup")
	register[DescribeDBClusterParameterGroupsMessage, DBClusterParameterGroupsMessage](s, "DescribeDBClusterParameterGroups")
	register[DescribeDBClusterParametersMessage, DBClusterParameterGroupDetails](s, "DescribeDBClusterParameters")
	register[DescribeDBClusterSnapshotsMessage, DBClusterSnapshotMessage](s, "DescribeDBClusterSnapshots")
	register[DescribeDBClustersMessage, DBClusterMessage](s, "DescribeDBClusters")
	register[DescribeDBEngineVersionsMessage, DBEngineVersionMessage](s, "DescribeDBEngineVersions")
	register[DescribeDBInstancesMessage, DBInstanceMessage](s, "DescribeDBInstances")
	register[DescribeDBParameterGroupsMessage, DBParameterGroupsMessage](s, "DescribeDBParameterGroups")
	register[DescribeDBParametersMessage, DBParameterGroupDetails](s, "DescribeDBParameters")
	register[DescribeDBSnapshotsMessage, DBSnapshotMessage](s, "DescribeDBSnapshots")
	register[DescribeDBSubnetGroupsMessage, DBSubnetGroupMessage](s, "DescribeDBSubnetGroups")
	register[DescribeGlobalClustersMessage, GlobalClustersMessage](s, "DescribeGlobalClusters")
	register[DescribeOptionGroupsMessage, OptionGroups](s, "DescribeOptionGroups")
	register[DescribePendingMaintenanceActionsMessage, PendingMaintenanceActionsMessage](s, "DescribePendingMaintenanceActions")
	register[FailoverDBClusterMessage, FailoverDBClusterResult](s, "FailoverDBCluster")
	register[ListTagsForResourceMessage, TagListMessage](s, "ListTagsForResource")
	register[ModifyDBClusterMessage, ModifyDBClusterResult](s, "ModifyDBCluster")
	register[ModifyDBClusterParameterGroupMessage, DBClusterParameterGroupNameMessage](s, "ModifyDBClusterParameterGroup")
	register[ModifyDBInstanceMessage, ModifyDBInstanceResult](s, "ModifyDBInstance")
	register[ModifyDBParameterGroupMessage, DBParameterGroupNameMessage](s, "ModifyDBParameterGroup")
	register[ModifyDBSubnetGroupMessage, ModifyDBSubnetGroupResult](s, "ModifyDBSubnetGroup")
	register[ModifyOptionGroupMessage, ModifyOptionGroupResult](s, "ModifyOptionGroup")
	register[RebootDBInstanceMessage, RebootDBInstanceResult](s, "RebootDBInstance")
	register[RemoveTagsFromResourceMessage, struct{}](s, "RemoveTagsFromResource")
	register[ResetDBClusterParameterGroupMessage, DBClusterParameterGroupNameMessage](s, "ResetDBClusterParameterGroup")
	register[ResetDBParameterGroupMessage, DBParameterGroupNameMessage](s, "ResetDBParameterGroup")
	register[RestoreDBClusterFromSnapshotMessage, RestoreDBClusterFromSnapshotResult](s, "RestoreDBClusterFromSnapshot")
	register[RestoreDBInstanceFromDBSnapshotMessage, RestoreDBInstanceFromDBSnapshotResult](s, "RestoreDBInstanceFromDBSnapshot")
	register[StartDBInstanceMessage, StartDBInstanceResult](s, "StartDBInstance")
	register[StopDBInstanceMessage, StopDBInstanceResult](s, "StopDBInstance")
}
