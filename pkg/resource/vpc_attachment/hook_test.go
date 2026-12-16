// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package vpc_attachment

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackcondition "github.com/aws-controllers-k8s/runtime/pkg/condition"
	ackerr "github.com/aws-controllers-k8s/runtime/pkg/errors"
	ackrequeue "github.com/aws-controllers-k8s/runtime/pkg/requeue"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/networkmanager/types"
	"github.com/aws/smithy-go"

	svcapitypes "github.com/aws-controllers-k8s/networkmanager-controller/apis/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

// sortedCopy returns a sorted copy of a string slice so test assertions do
// not depend on map iteration order.
func sortedCopy(s []string) []string {
	out := append([]string{}, s...)
	sort.Strings(out)
	return out
}

func TestSubnetARNDelta(t *testing.T) {
	tests := []struct {
		name         string
		desired      []*string
		latest       []*string
		wantToAdd    []string
		wantToRemove []string
	}{
		{
			name:         "no change",
			desired:      []*string{strPtr("arn:subnet-1"), strPtr("arn:subnet-2")},
			latest:       []*string{strPtr("arn:subnet-1"), strPtr("arn:subnet-2")},
			wantToAdd:    nil,
			wantToRemove: nil,
		},
		{
			name:         "add one subnet",
			desired:      []*string{strPtr("arn:subnet-1"), strPtr("arn:subnet-2")},
			latest:       []*string{strPtr("arn:subnet-1")},
			wantToAdd:    []string{"arn:subnet-2"},
			wantToRemove: nil,
		},
		{
			name:         "remove one subnet",
			desired:      []*string{strPtr("arn:subnet-1")},
			latest:       []*string{strPtr("arn:subnet-1"), strPtr("arn:subnet-2")},
			wantToAdd:    nil,
			wantToRemove: []string{"arn:subnet-2"},
		},
		{
			name:         "simultaneous add and remove",
			desired:      []*string{strPtr("arn:subnet-1"), strPtr("arn:subnet-3")},
			latest:       []*string{strPtr("arn:subnet-1"), strPtr("arn:subnet-2")},
			wantToAdd:    []string{"arn:subnet-3"},
			wantToRemove: []string{"arn:subnet-2"},
		},
		{
			name:         "empty desired removes everything",
			desired:      nil,
			latest:       []*string{strPtr("arn:subnet-1"), strPtr("arn:subnet-2")},
			wantToAdd:    nil,
			wantToRemove: []string{"arn:subnet-1", "arn:subnet-2"},
		},
		{
			name:         "empty latest adds everything",
			desired:      []*string{strPtr("arn:subnet-1"), strPtr("arn:subnet-2")},
			latest:       nil,
			wantToAdd:    []string{"arn:subnet-1", "arn:subnet-2"},
			wantToRemove: nil,
		},
		{
			name:         "both empty",
			desired:      nil,
			latest:       nil,
			wantToAdd:    nil,
			wantToRemove: nil,
		},
		{
			name:         "nil elements in either list are skipped, not treated as empty-string ARNs",
			desired:      []*string{strPtr("arn:subnet-1"), nil},
			latest:       []*string{nil, strPtr("arn:subnet-2")},
			wantToAdd:    []string{"arn:subnet-1"},
			wantToRemove: []string{"arn:subnet-2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toAdd, toRemove := subnetARNDelta(tt.desired, tt.latest)
			assert.Equal(t, sortedCopy(tt.wantToAdd), sortedCopy(toAdd), "toAdd mismatch")
			assert.Equal(t, sortedCopy(tt.wantToRemove), sortedCopy(toRemove), "toRemove mismatch")
		})
	}
}

// TestSubnetARNDelta_IdempotentRetry verifies that calling subnetARNDelta
// again after a delta has already been "applied" (latest now matches
// desired) produces no further changes, so a retried or requeued
// reconciliation does not resend a stale Add/Remove pair.
func TestSubnetARNDelta_IdempotentRetry(t *testing.T) {
	desired := []*string{strPtr("arn:subnet-1"), strPtr("arn:subnet-3")}
	latestBeforeApply := []*string{strPtr("arn:subnet-1"), strPtr("arn:subnet-2")}

	toAdd, toRemove := subnetARNDelta(desired, latestBeforeApply)
	assert.ElementsMatch(t, []string{"arn:subnet-3"}, toAdd)
	assert.ElementsMatch(t, []string{"arn:subnet-2"}, toRemove)

	// Simulate AWS having applied the update: latest now equals desired.
	latestAfterApply := desired
	toAdd, toRemove = subnetARNDelta(desired, latestAfterApply)
	assert.Empty(t, toAdd)
	assert.Empty(t, toRemove)
}

func TestSyncVPCAttachmentSpec(t *testing.T) {
	rm := &resourceManager{
		awsPartition: ackv1alpha1.AWSPartition("aws"),
		awsAccountID: ackv1alpha1.AWSAccountID("123456789012"),
	}

	t.Run("nil response leaves existing values unchanged", func(t *testing.T) {
		ko := &svcapitypes.VPCAttachment{}
		ko.Spec.Options = &svcapitypes.VPCOptions{DNSSupport: boolPtr(true)}
		ko.Spec.SubnetARNs = []*string{strPtr("arn:subnet-existing")}

		rm.syncVPCAttachmentSpec(ko, nil)

		assert.Equal(t, boolPtr(true), ko.Spec.Options.DNSSupport)
		assert.Equal(t, []*string{strPtr("arn:subnet-existing")}, ko.Spec.SubnetARNs)
	})

	t.Run("response refreshes declared mutable options and subnets", func(t *testing.T) {
		applianceMode := false
		dnsSupport := true
		ipv6Support := false
		securityGroupReferencing := true
		ko := &svcapitypes.VPCAttachment{}
		ko.Spec.Options = &svcapitypes.VPCOptions{
			ApplianceModeSupport:            boolPtr(true),
			DNSSupport:                      boolPtr(false),
			IPv6Support:                     boolPtr(true),
			SecurityGroupReferencingSupport: boolPtr(false),
		}
		ko.Status.AttachmentID = strPtr("attachment-00dc678834b8a2ba5")
		observed := &svcsdktypes.VpcAttachment{
			Options: &svcsdktypes.VpcOptions{
				ApplianceModeSupport:            &applianceMode,
				DnsSupport:                      &dnsSupport,
				Ipv6Support:                     &ipv6Support,
				SecurityGroupReferencingSupport: &securityGroupReferencing,
			},
			SubnetArns: []string{"arn:subnet-1", "arn:subnet-2"},
		}

		rm.syncVPCAttachmentSpec(ko, observed)

		require.NotNil(t, ko.Spec.Options)
		assert.Equal(t, &applianceMode, ko.Spec.Options.ApplianceModeSupport)
		assert.Equal(t, &dnsSupport, ko.Spec.Options.DNSSupport)
		assert.Equal(t, &ipv6Support, ko.Spec.Options.IPv6Support)
		assert.Equal(t, &securityGroupReferencing, ko.Spec.Options.SecurityGroupReferencingSupport)
		assert.Equal(t, []*string{strPtr("arn:subnet-1"), strPtr("arn:subnet-2")}, ko.Spec.SubnetARNs)
		require.NotNil(t, ko.Status.ACKResourceMetadata)
		require.NotNil(t, ko.Status.ACKResourceMetadata.ARN)
		assert.Equal(
			t,
			ackv1alpha1.AWSResourceName("arn:aws:networkmanager::123456789012:attachment/attachment-00dc678834b8a2ba5"),
			*ko.Status.ACKResourceMetadata.ARN,
		)
	})

	t.Run("omitted options remain unmanaged when the service returns defaults", func(t *testing.T) {
		desired := &svcapitypes.VPCAttachment{}
		latest := desired.DeepCopy()
		observed := &svcsdktypes.VpcAttachment{
			Options: &svcsdktypes.VpcOptions{
				ApplianceModeSupport:            boolPtr(false),
				DnsSupport:                      boolPtr(true),
				Ipv6Support:                     boolPtr(false),
				SecurityGroupReferencingSupport: boolPtr(false),
			},
		}

		rm.syncVPCAttachmentSpec(latest, observed)

		assert.Nil(t, latest.Spec.Options)
		delta := newResourceDelta(&resource{ko: desired}, &resource{ko: latest})
		assert.False(t, delta.DifferentAt("Spec.Options"))
	})

	t.Run("partial options observe only declared members", func(t *testing.T) {
		desired := &svcapitypes.VPCAttachment{}
		desired.Spec.Options = &svcapitypes.VPCOptions{DNSSupport: boolPtr(true)}
		latest := desired.DeepCopy()
		observed := &svcsdktypes.VpcAttachment{
			Options: &svcsdktypes.VpcOptions{
				ApplianceModeSupport:            boolPtr(false),
				DnsSupport:                      boolPtr(true),
				Ipv6Support:                     boolPtr(false),
				SecurityGroupReferencingSupport: boolPtr(false),
			},
		}

		rm.syncVPCAttachmentSpec(latest, observed)

		require.NotNil(t, latest.Spec.Options)
		assert.Nil(t, latest.Spec.Options.ApplianceModeSupport)
		assert.Equal(t, boolPtr(true), latest.Spec.Options.DNSSupport)
		assert.Nil(t, latest.Spec.Options.IPv6Support)
		assert.Nil(t, latest.Spec.Options.SecurityGroupReferencingSupport)
		delta := newResourceDelta(&resource{ko: desired}, &resource{ko: latest})
		assert.False(t, delta.DifferentAt("Spec.Options"))
	})

	t.Run("partial option drift remains detectable", func(t *testing.T) {
		desired := &svcapitypes.VPCAttachment{}
		desired.Spec.Options = &svcapitypes.VPCOptions{DNSSupport: boolPtr(true)}
		latest := desired.DeepCopy()
		observed := &svcsdktypes.VpcAttachment{
			Options: &svcsdktypes.VpcOptions{DnsSupport: boolPtr(false)},
		}

		rm.syncVPCAttachmentSpec(latest, observed)

		delta := newResourceDelta(&resource{ko: desired}, &resource{ko: latest})
		assert.True(t, delta.DifferentAt("Spec.Options.DNSSupport"))
	})

	t.Run("missing observed options clear declared values for drift detection", func(t *testing.T) {
		ko := &svcapitypes.VPCAttachment{}
		ko.Spec.Options = &svcapitypes.VPCOptions{DNSSupport: boolPtr(true)}
		ko.Spec.SubnetARNs = []*string{strPtr("arn:subnet-existing")}

		rm.syncVPCAttachmentSpec(ko, &svcsdktypes.VpcAttachment{})

		require.NotNil(t, ko.Spec.Options)
		assert.Nil(t, ko.Spec.Options.DNSSupport)
		assert.Nil(t, ko.Spec.SubnetARNs)
	})
}

func TestAttachmentARN(t *testing.T) {
	tests := []struct {
		name         string
		partition    string
		accountID    string
		attachmentID *string
		want         *string
	}{
		{
			name:         "commercial partition",
			partition:    "aws",
			accountID:    "123456789012",
			attachmentID: strPtr("attachment-00dc678834b8a2ba5"),
			want:         strPtr("arn:aws:networkmanager::123456789012:attachment/attachment-00dc678834b8a2ba5"),
		},
		{
			name:         "non-commercial partition",
			partition:    "aws-us-gov",
			accountID:    "123456789012",
			attachmentID: strPtr("attachment-00dc678834b8a2ba5"),
			want:         strPtr("arn:aws-us-gov:networkmanager::123456789012:attachment/attachment-00dc678834b8a2ba5"),
		},
		{
			name:         "missing attachment ID",
			partition:    "aws",
			accountID:    "123456789012",
			attachmentID: nil,
			want:         nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rm := &resourceManager{
				awsPartition: ackv1alpha1.AWSPartition(tt.partition),
				awsAccountID: ackv1alpha1.AWSAccountID(tt.accountID),
			}
			got := rm.attachmentARN(tt.attachmentID)
			if tt.want == nil {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, *tt.want, *got)
		})
	}
}

func TestIsAttachmentStateTransitionError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "invalid attachment state is recoverable",
			err: &smithy.GenericAPIError{
				Code:    "ValidationException",
				Message: "Core network attachment state is invalid",
			},
			want: true,
		},
		{
			name: "wrapped invalid attachment state is recoverable",
			err: errors.Join(
				errors.New("delete failed"),
				&smithy.GenericAPIError{
					Code:    "ValidationException",
					Message: "Core network attachment state is invalid while updating",
				},
			),
			want: true,
		},
		{
			name: "different validation error remains terminal",
			err: &smithy.GenericAPIError{
				Code:    "ValidationException",
				Message: "Attachment identifier is malformed",
			},
			want: false,
		},
		{
			name: "different API error remains unchanged",
			err: &smithy.GenericAPIError{
				Code:    "AccessDeniedException",
				Message: "Access denied",
			},
			want: false,
		},
		{
			name: "non API error remains unchanged",
			err:  errors.New("network error"),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isAttachmentStateTransitionError(tt.err))
		})
	}
}

func TestRequestPayloads(t *testing.T) {
	applianceMode := false
	dnsSupport := true
	ipv6Support := false
	securityGroupReferencing := true
	attachmentID := "attachment-0123456789abcdef0"
	coreNetworkID := "core-network-0123456789abcdef0"
	vpcARN := "arn:aws:ec2:us-west-2:123456789012:vpc/vpc-0123456789abcdef0"

	r := &resource{ko: &svcapitypes.VPCAttachment{}}
	r.ko.Spec.CoreNetworkID = &coreNetworkID
	r.ko.Spec.VPCARN = &vpcARN
	r.ko.Spec.SubnetARNs = []*string{strPtr("arn:aws:ec2:us-west-2:123456789012:subnet/subnet-0123456789abcdef0")}
	r.ko.Spec.Options = &svcapitypes.VPCOptions{
		ApplianceModeSupport:            &applianceMode,
		DNSSupport:                      &dnsSupport,
		IPv6Support:                     &ipv6Support,
		SecurityGroupReferencingSupport: &securityGroupReferencing,
	}
	r.ko.Status.AttachmentID = &attachmentID

	rm := &resourceManager{}

	t.Run("create payload preserves explicit boolean values", func(t *testing.T) {
		input, err := rm.newCreateRequestPayload(context.Background(), r)
		require.NoError(t, err)
		require.NotNil(t, input.Options)
		assert.Same(t, r.ko.Spec.Options.ApplianceModeSupport, input.Options.ApplianceModeSupport)
		assert.Same(t, r.ko.Spec.Options.DNSSupport, input.Options.DnsSupport)
		assert.Same(t, r.ko.Spec.Options.IPv6Support, input.Options.Ipv6Support)
		assert.Same(t, r.ko.Spec.Options.SecurityGroupReferencingSupport, input.Options.SecurityGroupReferencingSupport)
		assert.False(t, *input.Options.ApplianceModeSupport)
		assert.True(t, *input.Options.DnsSupport)
		assert.False(t, *input.Options.Ipv6Support)
		assert.True(t, *input.Options.SecurityGroupReferencingSupport)
		assert.Nil(t, input.RoutingPolicyLabel)
	})

	t.Run("update payload preserves explicit boolean values", func(t *testing.T) {
		input, err := rm.newUpdateRequestPayload(context.Background(), r, ackcompare.NewDelta())
		require.NoError(t, err)
		require.NotNil(t, input.Options)
		assert.Equal(t, &attachmentID, input.AttachmentId)
		assert.Same(t, r.ko.Spec.Options.ApplianceModeSupport, input.Options.ApplianceModeSupport)
		assert.Same(t, r.ko.Spec.Options.DNSSupport, input.Options.DnsSupport)
		assert.Same(t, r.ko.Spec.Options.IPv6Support, input.Options.Ipv6Support)
		assert.Same(t, r.ko.Spec.Options.SecurityGroupReferencingSupport, input.Options.SecurityGroupReferencingSupport)
	})

	t.Run("delete payload uses generated attachment ID", func(t *testing.T) {
		input, err := rm.newDeleteRequestPayload(r)
		require.NoError(t, err)
		assert.Equal(t, &attachmentID, input.AttachmentId)
	})
}

// vpcAttachmentResource builds a resource with an attachment ID, the given
// state, tags and subnets.
func vpcAttachmentResource(state string, tags []*svcapitypes.Tag, subnets []*string) *resource {
	r := &resource{ko: &svcapitypes.VPCAttachment{}}
	r.ko.Status.AttachmentID = strPtr("attachment-0123456789abcdef0")
	r.ko.Status.State = &state
	r.ko.Spec.Tags = tags
	r.ko.Spec.SubnetARNs = subnets
	return r
}

func TestSdkUpdateRequeuesTagChangesUntilAvailable(t *testing.T) {
	subnet1 := strPtr("arn:aws:ec2:us-west-2:123456789012:subnet/subnet-0123456789abcdef0")
	subnet2 := strPtr("arn:aws:ec2:us-west-2:123456789012:subnet/subnet-0123456789abcdef1")
	oldTags := []*svcapitypes.Tag{{Key: strPtr("k"), Value: strPtr("old")}}
	newTags := []*svcapitypes.Tag{{Key: strPtr("k"), Value: strPtr("new")}}

	for _, state := range []string{"UPDATING", "CREATING"} {
		for name, desiredSubnets := range map[string][]*string{
			"tags only":        {subnet1},
			"tags and subnets": {subnet1, subnet2},
		} {
			t.Run(state+"/"+name, func(t *testing.T) {
				desired := vpcAttachmentResource(state, newTags, desiredSubnets)
				latest := vpcAttachmentResource(state, oldTags, []*string{subnet1})
				delta := newResourceDelta(desired, latest)
				require.True(t, delta.DifferentAt("Spec.Tags"))

				// A nil sdkapi makes any AWS call panic, so this also proves
				// no tag API call happens before the updateable guard.
				rm := &resourceManager{
					awsPartition: ackv1alpha1.AWSPartition("aws"),
					awsAccountID: ackv1alpha1.AWSAccountID("123456789012"),
				}
				updated, err := rm.sdkUpdate(context.Background(), desired, latest, delta)
				assert.Nil(t, updated)
				var rq *ackrequeue.RequeueNeededAfter
				require.True(t, errors.As(err, &rq), "expected requeue, got %v", err)
				assert.Equal(t, 30*time.Second, rq.Duration())
				assert.False(t, errors.Is(err, ackerr.Terminal))
			})
		}
	}
}

func TestSyncTagsWithoutAttachmentID(t *testing.T) {
	desired := vpcAttachmentResource("AVAILABLE",
		[]*svcapitypes.Tag{{Key: strPtr("k"), Value: strPtr("new")}}, nil)
	latest := vpcAttachmentResource("AVAILABLE",
		[]*svcapitypes.Tag{{Key: strPtr("k"), Value: strPtr("old")}}, nil)
	latest.ko.Status.AttachmentID = nil

	// A nil sdkapi proves no tag API is called without an attachment ARN.
	rm := &resourceManager{}
	assert.NoError(t, rm.syncTags(context.Background(), desired, latest))
}

func TestSdkUpdateTagOnlyAvailableSkipsUpdate(t *testing.T) {
	tagList := []*svcapitypes.Tag{{Key: strPtr("k"), Value: strPtr("v")}}
	desired := vpcAttachmentResource("AVAILABLE", tagList, nil)
	desired.ko.Status.State = nil
	latest := vpcAttachmentResource("AVAILABLE", tagList, nil)
	delta := ackcompare.NewDelta()
	delta.Add("Spec.Tags", desired.ko.Spec.Tags, latest.ko.Spec.Tags)

	// Identical tag lists make SyncTags a no-op, and a nil sdkapi proves
	// UpdateVpcAttachment is not called for a tag-only delta.
	rm := &resourceManager{
		awsPartition: ackv1alpha1.AWSPartition("aws"),
		awsAccountID: ackv1alpha1.AWSAccountID("123456789012"),
	}
	updated, err := rm.sdkUpdate(context.Background(), desired, latest, delta)
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, desired.ko.Spec.Tags, updated.ko.Spec.Tags)
	require.NotNil(t, updated.ko.Status.State)
	assert.Equal(t, "AVAILABLE", *updated.ko.Status.State)
}

func TestSdkCreateMarksTagsPendingThenSyncs(t *testing.T) {
	// sdkCreate sets this Synced=False marker when Spec.Tags is set. The
	// runtime resets conditions on the next reconcile, and IsSynced decides
	// from Status.State alone, so the marker cannot keep the resource unsynced.
	r := vpcAttachmentResource("CREATING", nil, nil)
	msg := "Secondary sync required; resource will be requeued"
	ackcondition.SetSynced(r, corev1.ConditionFalse, &msg, nil)

	rm := &resourceManager{}
	synced, err := rm.IsSynced(context.Background(), r)
	require.NoError(t, err)
	assert.False(t, synced)

	r.ko.Status.State = strPtr("AVAILABLE")
	synced, err = rm.IsSynced(context.Background(), r)
	require.NoError(t, err)
	assert.True(t, synced)
}
