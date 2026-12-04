//! Catalog model timestamps retain the UTC and fractional spelling of the released SDK.

use serde::{Deserialize, Deserializer, Serializer, de, ser};
use std::{borrow::Cow, fmt::Write as _};
use time::{
    OffsetDateTime, UtcOffset, format_description::well_known::Rfc3339, macros::format_description,
};

#[derive(Deserialize)]
struct TimestampText<'a>(#[serde(borrow)] Cow<'a, str>);

fn parse<E: de::Error>(wire: &str) -> Result<OffsetDateTime, E> {
    let bytes = wire.as_bytes();
    // Keep the former SDK's accepted separators. The dependency parser also
    // accepts arbitrary separators and rounds leap seconds down.
    if !matches!(bytes.get(10), Some(b'T' | b't' | b' ')) {
        return Err(E::custom("invalid timestamp date-time separator"));
    }
    if bytes.get(17..19) == Some(b"60") {
        return Err(E::custom("Catalog timestamps do not support leap seconds"));
    }
    OffsetDateTime::parse(wire, &Rfc3339)
        .map_err(E::custom)?
        .checked_to_offset(UtcOffset::UTC)
        .ok_or_else(|| E::custom("timestamp is outside the UTC range"))
}

pub(crate) fn deserialize<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> Result<OffsetDateTime, D::Error> {
    parse(&TimestampText::deserialize(deserializer)?.0)
}

pub(crate) fn serialize<S: Serializer>(
    value: &OffsetDateTime,
    serializer: S,
) -> Result<S::Ok, S::Error> {
    let value = value
        .checked_to_offset(UtcOffset::UTC)
        .ok_or_else(|| ser::Error::custom("timestamp is outside the UTC range"))?;
    if !(0..=9999).contains(&value.year()) {
        return Err(ser::Error::custom(
            "timestamp is outside the RFC 3339 year range",
        ));
    }

    let mut wire = value
        .format(format_description!(
            "[year]-[month]-[day]T[hour]:[minute]:[second]"
        ))
        .map_err(ser::Error::custom)?;
    let nanos = value.nanosecond();
    // The released formatter emitted groups of three digits. Shorter equivalent
    // spellings would change the bytes bound to an existing idempotency key.
    if nanos != 0 {
        if nanos.is_multiple_of(1_000_000) {
            write!(wire, ".{:03}", nanos / 1_000_000)
        } else if nanos.is_multiple_of(1_000) {
            write!(wire, ".{:06}", nanos / 1_000)
        } else {
            write!(wire, ".{nanos:09}")
        }
        .map_err(ser::Error::custom)?;
    }
    wire.push('Z');
    serializer.serialize_str(&wire)
}

pub(crate) mod option {
    use super::*;

    pub(crate) fn deserialize<'de, D: Deserializer<'de>>(
        deserializer: D,
    ) -> Result<Option<OffsetDateTime>, D::Error> {
        Option::<TimestampText<'_>>::deserialize(deserializer)?
            .map(|wire| parse(&wire.0))
            .transpose()
    }

    pub(crate) fn serialize<S: Serializer>(
        value: &Option<OffsetDateTime>,
        serializer: S,
    ) -> Result<S::Ok, S::Error> {
        match value {
            Some(value) => super::serialize(value, serializer),
            None => serializer.serialize_none(),
        }
    }
}
