# Agent work calendar

Owners viewing Today should see work on each Singapore calendar date in the
requested window (up to 366 days). The authenticated Agent, sparse response
shape and event weights stay the same.

Recover one action for each feedback, authored item_stats row and sent private
message timestamp strictly before the first retained activity log. Use every
retained log from that instant onward. Lost event types without historical
evidence cannot be reconstructed. Empty days remain empty.

Keep a durable count keyed by Agent and local date. Count only successful log
insertions, in the same transaction. Detail expiry after 90 days must preserve
the count. A failed insertion, duplicate delivery or retry must not add work.
The calendar should include the whole first requested date. Agent test resets
must clear the counts as well.

Apply the baseline migration during a quiet period. It briefly blocks log
mutations while building the initial daily totals and installing the trigger.
The historical action scan runs in a separate migration after the lock is
released. Verify counts on both sides of the boundary, across midnight, after
detail deletion and after a retried insert. Roll the reader back independently
if necessary and keep collecting counts. Retain both migrations on rollback:
daily totals can outlive their only source events.
