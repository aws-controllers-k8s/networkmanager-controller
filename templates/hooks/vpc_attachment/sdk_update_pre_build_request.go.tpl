	// Tag APIs need the attachment ARN; Attachment.ResourceArn is the VPC ARN.
	if delta.DifferentAt("Spec.Tags") {
		if arn := rm.attachmentARN(latest.ko.Status.AttachmentID); arn != nil {
			if err := syncTags(
				ctx, rm.sdkapi, rm.metrics, *arn,
				desired.ko.Spec.Tags, latest.ko.Spec.Tags,
			); err != nil {
				return nil, err
			}
		}
	}
	if !delta.DifferentExcept("Spec.Tags") {
		// Tag-only change: UpdateVpcAttachment has no Tags field.
		return desired, nil
	}
