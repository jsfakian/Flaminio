//! Regenerate the shared pure-planner vectors; this enables no live initialization service.
#[path = "../tests/support/initialization_vectors.rs"]
mod vectors;
fn main() {
    let file = vectors::generate();
    // One complete case per line keeps the generated fixture small and its diffs reviewable.
    println!("{{\n  \"version\": {},\n  \"initial\": [", file.version);
    for (i, row) in file.initial.iter().enumerate() {
        println!(
            "    {}{}",
            serde_json::to_string(row).unwrap(),
            if i + 1 == file.initial.len() { "" } else { "," }
        );
    }
    println!("  ],\n  \"cases\": [");
    for (i, row) in file.cases.iter().enumerate() {
        println!(
            "    {}{}",
            serde_json::to_string(row).unwrap(),
            if i + 1 == file.cases.len() { "" } else { "," }
        );
    }
    println!("  ]\n}}");
}
