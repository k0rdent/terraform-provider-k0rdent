package provider

var (
	// takenOverKey identifies the row that took ownership. Its timestamp orders
	// marks from one clock. Different runners can disagree on the order.
	takenOverKey = privateKey[string]{"taken_over", "the mark of the takeover"}
	// leaveObjectKey records how many other rows must release this object
	// before deleting this row can remove it.
	leaveObjectKey = privateKey[int]{"leave_object", "that another row has the object"}
	// refreshedCountKey counts other marked rows for the command that saw them.
	refreshedCountKey = privateKey[int]{"refreshed_count", "how many other rows this command refreshed"}
	// sharedObjectKey records that a refresh met another row for the object. The
	// walk that plans a destroy refreshes nothing, and with `-target` it may not
	// meet that row at all.
	sharedObjectKey = privateKey[bool]{"shared_object", "that two rows have the object"}
	// oldCountKey tells a delete that leaveObjectKey is from an earlier command.
	oldCountKey = privateKey[bool]{"leave_object_old", "that an earlier refresh counted the rows"}
	// readByKey names the command that last refreshed a row with leaveObjectKey or
	// movingKey.
	readByKey = privateKey[string]{"read_by", "which command refreshed the row"}
	// movingKey marks a row whose delete stopped because its object was moving to
	// another address. No refresh clears it, so the next plan can refuse to repeat
	// that delete. It means nothing while the row keeps its address and ID.
	movingKey = privateKey[bool]{"moving", "that the object was moving to another address"}
	// movingDeposedKey says that the moving row is a deposed copy. Terraform plans
	// its delete again during the apply, so that delete can't be told to stop.
	movingDeposedKey = privateKey[bool]{"moving_deposed", "that the row of the moving object is a deposed copy"}
	// movingRemovedKey marks the planned delete of a moving row that an apply
	// removes. Terraform refreshes such a row and plans its delete in one walk.
	// The walk that plans a destroy refreshes nothing, and neither does a plan
	// with `-refresh=false`.
	movingRemovedKey = privateKey[bool]{"moving_removed", "that an apply removes a row whose object was moving"}
	// A later apply can't tell whether a peer saved the row after this delete
	// stopped waiting. Keep the original row until the move is resolved.
	aliasMoveStoppedKey = privateKey[bool]{"alias_move_stopped", "that a move across provider aliases stopped"}
	aliasMoveIDKey      = privateKey[string]{"alias_move_id", "which move across provider aliases stopped"}
	aliasClaimFailedKey = privateKey[bool]{"alias_claim_failed", "that the other provider alias ended its takeover without saving a row"}
)
