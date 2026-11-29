//! Run as a consumer of the published 0.1.2 crate (see README.md).
use open_agentic_catalog::{AuditEventPage, ListReviewSubmissionsResponse, ReviewSubmission};
use serde::de::DeserializeOwned;
use serde_json::{Value, from_value, json};
use std::path::Path;

fn refuses<T: DeserializeOwned>(input: Value, diagnostic: &str) {
    match from_value::<T>(input) {
        Err(error) => assert!(error.to_string().contains(diagnostic), "{error}"),
        Ok(_) => panic!("released decoder unexpectedly accepted {diagnostic}"),
    }
}

fn main() {
    let directory = std::env::args().nth(1).expect("fixture directory");
    let read = |name: &str| -> Value {
        serde_json::from_slice(&std::fs::read(Path::new(&directory).join(name)).unwrap()).unwrap()
    };
    let review = read("review-v1.json");
    let detail = review["detail"].clone();
    let mut queue = review["queue"].clone();
    let control: ReviewSubmission = from_value(detail.clone()).unwrap();
    assert_eq!(control.state.as_str(), "rejected");
    let page: ListReviewSubmissionsResponse = from_value(queue.clone()).unwrap();
    assert_eq!(page.items.len(), 1);
    assert_eq!(page.items[0].id, control.id);
    assert_eq!(page.items[0].state, control.state);
    let audit: AuditEventPage =
        from_value(json!({"items": read("export-v1.json")["events"]})).unwrap();
    assert_eq!(audit.items.len(), 2);
    assert_eq!(audit.items[1].action.as_str(), "review_submission.reject");

    let mut changed = detail.clone();
    changed["state"] = json!("withdrawn");
    refuses::<ReviewSubmission>(changed, "unknown variant `withdrawn`");
    queue["items"][0]["state"] = json!("withdrawn");
    refuses::<ListReviewSubmissionsResponse>(queue, "unknown variant `withdrawn`");

    let mut extended = detail.clone();
    extended["withdrawal"] = json!({"reason": "Replace stale evidence"});
    refuses::<ReviewSubmission>(extended, "unknown field `withdrawal`");
    let mut decision = detail;
    decision["decisions"][0]["action"] = json!("withdraw");
    refuses::<ReviewSubmission>(decision, "unknown variant `withdraw`");

    let audit_page = json!({"items": read("withdrawal-export-v1.json")["events"]});
    refuses::<AuditEventPage>(audit_page, "unknown variant `review_submission.withdrawn`");
    println!(
        "Released review detail, queue and audit controls passed; all five proposed shapes were refused."
    );
}
