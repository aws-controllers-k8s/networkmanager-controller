	// Requeue when DeleteAttachment rejects a request during a state transition.
	if err != nil && isAttachmentStateTransitionError(err) {
		return r, requeueWaitWhileDeleting
	}
	// DeleteAttachment is asynchronous; wait for ReadOne to report NotFound.
	if err == nil {
		return r, requeueWaitWhileDeleting
	}
