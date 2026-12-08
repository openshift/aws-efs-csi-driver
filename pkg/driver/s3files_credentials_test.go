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
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/golang/mock/gomock"
	"github.com/kubernetes-sigs/aws-efs-csi-driver/pkg/cloud"
	"github.com/kubernetes-sigs/aws-efs-csi-driver/pkg/driver/mocks"
	"github.com/kubernetes-sigs/aws-efs-csi-driver/pkg/util"
)

const (
	testWebIdentityRoleArn   = "arn:aws:iam::111122223333:role/EFS-CSI-Driver-Role"
	testWebIdentityTokenFile = "/var/run/secrets/openshift/serviceaccount/token"

	// The credentials file the OpenShift cloud-credential-operator writes for STS.
	webIdentityProfile = `[default]
sts_regional_endpoints = regional
role_arn = ` + testWebIdentityRoleArn + `
web_identity_token_file = ` + testWebIdentityTokenFile + `
`
	staticKeysProfile = `[default]
aws_access_key_id = AKIAIOSFODNN7EXAMPLE
aws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY
`
)

var testWebIdentityMountOptions = []string{
	"rolearn=" + testWebIdentityRoleArn,
	"jwtpath=" + testWebIdentityTokenFile,
}

// setAWSEnv clears the AWS environment variables the SDK reads and points
// AWS_CONFIG_FILE to a file with the given content ("" leaves it unset).
func setAWSEnv(t *testing.T, configFileContent string) {
	t.Helper()
	for _, name := range []string{
		"AWS_CONFIG_FILE",
		"AWS_SHARED_CREDENTIALS_FILE",
		"AWS_PROFILE",
		"AWS_ROLE_ARN",
		"AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_ACCESS_KEY_ID",
		"AWS_SECRET_ACCESS_KEY",
		"AWS_SESSION_TOKEN",
	} {
		t.Setenv(name, "")
	}
	if configFileContent == "" {
		return
	}
	path := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(path, []byte(configFileContent), 0600); err != nil {
		t.Fatalf("failed to write AWS config file: %v", err)
	}
	t.Setenv("AWS_CONFIG_FILE", path)
}

func TestS3FilesWebIdentityMountOptions(t *testing.T) {
	testCases := []struct {
		name     string
		config   string
		env      map[string]string
		expected []string
	}{
		{
			name:     "web identity profile (OpenShift STS)",
			config:   webIdentityProfile,
			expected: testWebIdentityMountOptions,
		},
		{
			name:     "no shared config file",
			expected: nil,
		},
		{
			name:     "static access keys",
			config:   staticKeysProfile,
			expected: nil,
		},
		{
			name:     "IRSA environment variables are left to efs-utils",
			config:   webIdentityProfile,
			env:      map[string]string{"AWS_ROLE_ARN": testWebIdentityRoleArn, "AWS_WEB_IDENTITY_TOKEN_FILE": testWebIdentityTokenFile},
			expected: nil,
		},
		{
			name: "named profile from AWS_PROFILE",
			config: staticKeysProfile + `
[profile driver]
role_arn = ` + testWebIdentityRoleArn + `
web_identity_token_file = ` + testWebIdentityTokenFile + `
`,
			env:      map[string]string{"AWS_PROFILE": "driver"},
			expected: testWebIdentityMountOptions,
		},
		{
			name:     "missing profile",
			config:   webIdentityProfile,
			env:      map[string]string{"AWS_PROFILE": "missing"},
			expected: nil,
		},
		{
			name: "role chained through source_profile",
			config: `[default]
role_arn = ` + testWebIdentityRoleArn + `
source_profile = base

[profile base]
aws_access_key_id = AKIAIOSFODNN7EXAMPLE
aws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY
`,
			expected: nil,
		},
		{
			name: "role_arn without web_identity_token_file",
			config: `[default]
role_arn = ` + testWebIdentityRoleArn + `
credential_source = Ec2InstanceMetadata
`,
			expected: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			setAWSEnv(t, tc.config)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			got := s3FilesWebIdentityMountOptions(context.Background())
			if !reflect.DeepEqual(got, tc.expected) {
				t.Errorf("expected %v, got %v", tc.expected, got)
			}
		})
	}
}

func TestS3FilesWebIdentityMountOptionsCredentialsFile(t *testing.T) {
	setAWSEnv(t, "")
	path := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(path, []byte(webIdentityProfile), 0600); err != nil {
		t.Fatalf("failed to write AWS credentials file: %v", err)
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", path)

	got := s3FilesWebIdentityMountOptions(context.Background())
	if !reflect.DeepEqual(got, testWebIdentityMountOptions) {
		t.Errorf("expected %v, got %v", testWebIdentityMountOptions, got)
	}
}

func TestHasCredentialsMountOption(t *testing.T) {
	testCases := []struct {
		options  []string
		expected bool
	}{
		{options: nil, expected: false},
		{options: []string{"tls", "accesspoint=fsap-abcd1234"}, expected: false},
		{options: []string{"tls", "rolearn=" + testWebIdentityRoleArn}, expected: true},
		{options: []string{"jwtpath=/token"}, expected: true},
		{options: []string{"awsprofile=driver"}, expected: true},
		{options: []string{"RoleArn=" + testWebIdentityRoleArn}, expected: true},
	}
	for _, tc := range testCases {
		if got := hasCredentialsMountOption(tc.options); got != tc.expected {
			t.Errorf("hasCredentialsMountOption(%v): expected %v, got %v", tc.options, tc.expected, got)
		}
	}
}

func TestNodePublishVolumeWebIdentity(t *testing.T) {
	volCap := func(mountFlags ...string) *csi.VolumeCapability {
		return &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{
				Mount: &csi.VolumeCapability_MountVolume{MountFlags: mountFlags},
			},
			AccessMode: &csi.VolumeCapability_AccessMode{
				Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
			},
		}
	}

	testCases := []struct {
		name         string
		config       string
		volumeId     string
		volCap       *csi.VolumeCapability
		expectedArgs []interface{}
	}{
		{
			name:         "S3 Files mount uses the web identity role",
			config:       webIdentityProfile,
			volumeId:     "s3files:fs-abcd1234::fsap-abcd1234",
			volCap:       volCap(),
			expectedArgs: []interface{}{"fs-abcd1234:/", targetPath, "s3files", append([]string{"accesspoint=fsap-abcd1234", "tls"}, testWebIdentityMountOptions...)},
		},
		{
			name:         "S3 Files mount with static keys is unchanged",
			config:       staticKeysProfile,
			volumeId:     "s3files:fs-abcd1234::fsap-abcd1234",
			volCap:       volCap(),
			expectedArgs: []interface{}{"fs-abcd1234:/", targetPath, "s3files", []string{"accesspoint=fsap-abcd1234", "tls"}},
		},
		{
			name:         "S3 Files mount keeps user selected credentials",
			config:       webIdentityProfile,
			volumeId:     "s3files:fs-abcd1234::fsap-abcd1234",
			volCap:       volCap("awsprofile=other"),
			expectedArgs: []interface{}{"fs-abcd1234:/", targetPath, "s3files", []string{"accesspoint=fsap-abcd1234", "tls", "awsprofile=other"}},
		},
		{
			name:         "EFS mount is unchanged",
			config:       webIdentityProfile,
			volumeId:     "fs-abcd1234::fsap-abcd1234",
			volCap:       volCap(),
			expectedArgs: []interface{}{"fs-abcd1234:/", targetPath, "efs", []string{"accesspoint=fsap-abcd1234", "tls"}},
		},
		{
			name:         "EFS mount with iam is unchanged",
			config:       webIdentityProfile,
			volumeId:     "fs-abcd1234::fsap-abcd1234",
			volCap:       volCap("iam"),
			expectedArgs: []interface{}{"fs-abcd1234:/", targetPath, "efs", []string{"accesspoint=fsap-abcd1234", "tls", "iam"}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			setAWSEnv(t, tc.config)
			t.Setenv("CSI_NODE_MEMORY_LIMIT", strconv.Itoa(minMemoryInBytesToEnableS3ReadCache*2))

			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()
			mockMounter, driver, ctx := setup(mockCtrl, NewVolStatter(), false, UnsetMaxInflightMountCounts)
			mockMounter.EXPECT().MakeDir(gomock.Eq(targetPath)).Return(nil)
			mockMounter.EXPECT().Mount(tc.expectedArgs[0], tc.expectedArgs[1], tc.expectedArgs[2], tc.expectedArgs[3]).Return(nil)

			_, err := driver.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
				VolumeId:         tc.volumeId,
				VolumeCapability: tc.volCap,
				TargetPath:       targetPath,
			})
			if err != nil {
				t.Fatalf("NodePublishVolume failed: %v", err)
			}
		})
	}
}

func TestDeleteVolumeWebIdentity(t *testing.T) {
	const (
		apId = "fsap-abcd1234"
		fsId = "fs-abcd1234"
	)

	testCases := []struct {
		name            string
		volumeId        string
		fsType          util.FileSystemType
		expectedOptions []string
	}{
		{
			name:            "S3 Files cleanup mount uses the web identity role",
			volumeId:        "s3files:" + fsId + "::" + apId,
			fsType:          util.FileSystemTypeS3Files,
			expectedOptions: append([]string{"tls", "iam"}, testWebIdentityMountOptions...),
		},
		{
			name:            "EFS cleanup mount is unchanged",
			volumeId:        fsId + "::" + apId,
			fsType:          util.FileSystemTypeEFS,
			expectedOptions: []string{"tls", "iam"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			setAWSEnv(t, webIdentityProfile)

			mockCtl := gomock.NewController(t)
			defer mockCtl.Finish()
			mockCloud := mocks.NewMockCloud(mockCtl)
			mockMounter := mocks.NewMockMounter(mockCtl)

			driver := &Driver{
				endpoint:                 "endpoint",
				cloud:                    mockCloud,
				mounter:                  mockMounter,
				gidAllocator:             NewGidAllocator(),
				lockManager:              NewLockManagerMap(),
				deleteAccessPointRootDir: true,
			}

			accessPoint := &cloud.AccessPoint{
				AccessPointId:      apId,
				FileSystemId:       fsId,
				AccessPointRootDir: "/testDir",
			}
			dirPresent := mocks.NewMockFileInfo("testFile", 0, 0755, time.Now(), true, nil)

			ctx := context.Background()
			mockCloud.EXPECT().DescribeAccessPoint(gomock.Eq(ctx), gomock.Eq(apId), gomock.Eq(fsId), gomock.Eq(tc.fsType)).Return(accessPoint, nil)
			mockMounter.EXPECT().MakeDir(gomock.Any()).Return(nil)
			mockMounter.EXPECT().IsLikelyNotMountPoint(gomock.Any()).Return(true, nil)
			mockMounter.EXPECT().Mount(fsId, gomock.Any(), tc.fsType.String(), tc.expectedOptions).Return(nil)
			mockMounter.EXPECT().Stat(gomock.Any()).Return(dirPresent, nil)
			mockMounter.EXPECT().Unmount(gomock.Any()).Return(nil)
			mockCloud.EXPECT().DeleteAccessPoint(gomock.Eq(ctx), gomock.Eq(apId), gomock.Eq(tc.fsType)).Return(nil)

			if _, err := driver.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: tc.volumeId}); err != nil {
				t.Fatalf("DeleteVolume failed: %v", err)
			}
		})
	}
}
