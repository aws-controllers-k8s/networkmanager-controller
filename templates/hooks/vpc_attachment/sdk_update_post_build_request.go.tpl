	// UpdateVpcAttachment takes subnet additions and removals, so send the
	// exact delta against the latest observed subnets.
	if delta.DifferentAt("Spec.SubnetARNs") {
		toAdd, toRemove := subnetARNDelta(desired.ko.Spec.SubnetARNs, latest.ko.Spec.SubnetARNs)
		input.AddSubnetArns = toAdd
		input.RemoveSubnetArns = toRemove
	}
