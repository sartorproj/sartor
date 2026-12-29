-- The points of the grid that are less than lookback seconds after a sample at t.
arrayJoin(range(
    toUInt32(intDiv(t + {step:UInt32} - 1, {step:UInt32}) * {step:UInt32}),
    toUInt32(t + {lookback:UInt32}),
    {step:UInt32}
))
