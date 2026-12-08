/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package driver

import (
	"context"
	"strings"

	"github.com/aws/aws-sdk-go-v2/config"
	"k8s.io/klog/v2"
)

const (
	// efs-utils mount options that make a single mount assume a role with a
	// web identity token (AssumeRoleWithWebIdentity).
	roleArnMountOption = "rolearn"
	jwtPathMountOption = "jwtpath"
	// efs-utils mount option that selects a named AWS profile.
	awsProfileMountOption = "awsprofile"
)

// s3FilesWebIdentityMountOptions returns the efs-utils "rolearn" and "jwtpath"
// mount options for an S3 Files mount when the driver's AWS SDK credentials come
// from a web identity profile in a shared config file, for example:
//
//	[default]
//	role_arn = arn:aws:iam::111122223333:role/driver-role
//	web_identity_token_file = /var/run/secrets/openshift/serviceaccount/token
//
// OpenShift with AWS STS delivers the driver credentials this way. The AWS SDK
// resolves such a profile, but efs-utils does not: without an explicit profile
// that has static keys, efs-utils falls back to the EC2 instance role. S3 Files
// mounts are always IAM authorized, so they would use a different identity than
// the driver's AWS API calls, and they would be denied unless the instance role
// is granted S3 Files client access. The per-mount options make efs-utils assume
// the same role as the SDK, for that mount only.
//
// It returns nil, so the mount options are left unchanged, when:
//   - the driver is not pointed to a shared config or credentials file
//     (AWS_CONFIG_FILE / AWS_SHARED_CREDENTIALS_FILE are unset),
//   - AWS_ROLE_ARN is set (IRSA), which efs-utils already reads by itself,
//   - the profile does not exist or has no role_arn with web_identity_token_file
//     (e.g. static access keys, or a role chained through source_profile).
//
// Callers must use it for S3 Files mounts only. Amazon EFS mounts intentionally
// keep the existing efs-utils credential lookup.
func s3FilesWebIdentityMountOptions(ctx context.Context) []string {
	envCfg, err := config.NewEnvConfig()
	if err != nil {
		klog.V(4).Infof("S3 Files: cannot read AWS environment configuration, not adding web identity mount options: %v", err)
		return nil
	}
	if envCfg.SharedConfigFile == "" && envCfg.SharedCredentialsFile == "" {
		return nil
	}
	if envCfg.RoleARN != "" {
		// IRSA style environment variables, efs-utils reads them by itself.
		return nil
	}

	profile := envCfg.SharedConfigProfile
	if profile == "" {
		profile = "default"
	}

	sharedCfg, err := config.LoadSharedConfigProfile(ctx, profile, func(o *config.LoadSharedConfigOptions) {
		// An empty slice means no file of that kind; nil would mean the SDK default location.
		o.ConfigFiles = []string{}
		o.CredentialsFiles = []string{}
		if envCfg.SharedConfigFile != "" {
			o.ConfigFiles = []string{envCfg.SharedConfigFile}
		}
		if envCfg.SharedCredentialsFile != "" {
			o.CredentialsFiles = []string{envCfg.SharedCredentialsFile}
		}
	})
	if err != nil {
		klog.V(4).Infof("S3 Files: cannot load AWS profile %q, not adding web identity mount options: %v", profile, err)
		return nil
	}
	if sharedCfg.RoleARN == "" || sharedCfg.WebIdentityTokenFile == "" || sharedCfg.SourceProfileName != "" {
		return nil
	}

	klog.V(4).Infof("S3 Files: using web identity role %s from AWS profile %q for the mount", sharedCfg.RoleARN, profile)
	return []string{
		roleArnMountOption + "=" + sharedCfg.RoleARN,
		jwtPathMountOption + "=" + sharedCfg.WebIdentityTokenFile,
	}
}

// hasCredentialsMountOption reports whether the mount options already select
// the credentials efs-utils uses, in which case the driver must not add its own.
func hasCredentialsMountOption(options []string) bool {
	for _, o := range options {
		name, _, _ := strings.Cut(strings.ToLower(o), "=")
		switch name {
		case roleArnMountOption, jwtPathMountOption, awsProfileMountOption:
			return true
		}
	}
	return false
}
