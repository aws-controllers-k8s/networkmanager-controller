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
	"fmt"
	"strings"
	"time"

	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackrequeue "github.com/aws-controllers-k8s/runtime/pkg/requeue"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/networkmanager/types"
	"github.com/aws/smithy-go"

	svcapitypes "github.com/aws-controllers-k8s/networkmanager-controller/apis/v1alpha1"
	"github.com/aws-controllers-k8s/networkmanager-controller/pkg/tags"
)

var (
	// requeueWaitWhileDeleting keeps the finalizer while AWS completes an
	// asynchronous attachment deletion or another state transition.
	requeueWaitWhileDeleting = ackrequeue.NeededAfter(nil, 15*time.Second)
)

const attachmentStateInvalidMessage = "Core network attachment state is invalid"

// isAttachmentStateTransitionError identifies the validation response returned
// when DeleteAttachment races an in-progress Cloud WAN state transition. Other
// ValidationException responses retain their normal terminal behavior.
func isAttachmentStateTransitionError(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) &&
		apiErr.ErrorCode() == "ValidationException" &&
		strings.Contains(apiErr.ErrorMessage(), attachmentStateInvalidMessage)
}

// syncVPCAttachmentSpec refreshes mutable fields that are siblings of the
// Attachment output wrapper. The generator flattens Attachment into top-level
// Status and Spec.Tags; Options and SubnetArns still need to be observed from
// the enclosing VpcAttachment response for accurate update deltas. Option
// members omitted from the desired resource remain unmanaged and are not
// populated with service defaults.
func (rm *resourceManager) syncVPCAttachmentSpec(
	ko *svcapitypes.VPCAttachment,
	observed *svcsdktypes.VpcAttachment,
) {
	if observed == nil {
		return
	}
	if ko.Spec.Options != nil {
		var observedOptions svcsdktypes.VpcOptions
		if observed.Options != nil {
			observedOptions = *observed.Options
		}
		if ko.Spec.Options.ApplianceModeSupport != nil {
			ko.Spec.Options.ApplianceModeSupport = observedOptions.ApplianceModeSupport
		}
		if ko.Spec.Options.DNSSupport != nil {
			ko.Spec.Options.DNSSupport = observedOptions.DnsSupport
		}
		if ko.Spec.Options.IPv6Support != nil {
			ko.Spec.Options.IPv6Support = observedOptions.Ipv6Support
		}
		if ko.Spec.Options.SecurityGroupReferencingSupport != nil {
			ko.Spec.Options.SecurityGroupReferencingSupport = observedOptions.SecurityGroupReferencingSupport
		}
	}
	if observed.SubnetArns != nil {
		ko.Spec.SubnetARNs = aws.StringSlice(observed.SubnetArns)
	} else {
		ko.Spec.SubnetARNs = nil
	}
	if arn := rm.attachmentARN(ko.Status.AttachmentID); arn != nil {
		if ko.Status.ACKResourceMetadata == nil {
			ko.Status.ACKResourceMetadata = &ackv1alpha1.ResourceMetadata{}
		}
		resourceARN := ackv1alpha1.AWSResourceName(*arn)
		ko.Status.ACKResourceMetadata.ARN = &resourceARN
	}
}

// attachmentARN returns the Network Manager attachment ARN required by the tag
// APIs. Attachment.ResourceArn identifies the attached VPC for this resource
// type, so the attachment ARN must be constructed from controller identity and
// the generated attachment ID.
func (rm *resourceManager) attachmentARN(attachmentID *string) *string {
	if attachmentID == nil {
		return nil
	}
	arn := fmt.Sprintf(
		"arn:%s:networkmanager::%s:attachment/%s",
		rm.awsPartition,
		rm.awsAccountID,
		*attachmentID,
	)
	return &arn
}

// syncTags applies Spec.Tags through TagResource and UntagResource. The tag
// APIs need the attachment ARN; Attachment.ResourceArn is the VPC ARN.
func (rm *resourceManager) syncTags(
	ctx context.Context,
	desired *resource,
	latest *resource,
) error {
	arn := rm.attachmentARN(latest.ko.Status.AttachmentID)
	if arn == nil {
		return nil
	}
	return tags.SyncTags(
		ctx, rm.sdkapi, rm.metrics, *arn,
		desired.ko.Spec.Tags, latest.ko.Spec.Tags,
	)
}

// subnetARNDelta returns the exact subnet ARNs to add and remove for
// UpdateVpcAttachment, whose API models membership changes as deltas rather
// than as a full replacement list.
func subnetARNDelta(desired, latest []*string) (toAdd, toRemove []string) {
	desiredSet := make(map[string]bool, len(desired))
	for _, arn := range desired {
		if arn != nil {
			desiredSet[*arn] = true
		}
	}
	latestSet := make(map[string]bool, len(latest))
	for _, arn := range latest {
		if arn != nil {
			latestSet[*arn] = true
		}
	}
	for arn := range desiredSet {
		if !latestSet[arn] {
			toAdd = append(toAdd, arn)
		}
	}
	for arn := range latestSet {
		if !desiredSet[arn] {
			toRemove = append(toRemove, arn)
		}
	}
	return toAdd, toRemove
}
