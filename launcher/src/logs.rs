//! Bounded buffer for output. The launcher always drains the pipe of an app, so a slow or missing reader never blocks it. Builds wait instead, so their output is complete.

use std::collections::VecDeque;

const CAPACITY: usize = 64 * 1024;
/// Most bytes read from a pipe at once.
pub const READ: usize = 16 * 1024;
/// Largest chunk returned at once; JSON escaping can grow it sixfold and it still fits one message.
const CHUNK: usize = 16 * 1024;

/// Keeps the most recent output and counts what had to be dropped.
#[derive(Default)]
pub struct Ring {
    data: VecDeque<u8>,
    dropped: u64,
}

impl Ring {
    pub fn push(&mut self, bytes: &[u8]) {
        self.data.extend(bytes);
        let excess = self.data.len().saturating_sub(CAPACITY);
        self.data.drain(..excess);
        self.dropped += excess as u64;
    }

    /// Reports whether another read could push out older output.
    pub fn is_full(&self) -> bool {
        self.data.len() + READ > CAPACITY
    }

    pub fn is_empty(&self) -> bool {
        self.data.is_empty()
    }

    /// Removes the oldest chunk, preferably ending at a line break, and returns it with the number of bytes dropped before it.
    pub fn take(&mut self) -> (String, u64) {
        let mut size = self.data.len().min(CHUNK);
        if size < self.data.len() {
            if let Some(line) = self.data.iter().take(size).rposition(|b| *b == b'\n') {
                size = line + 1;
            }
        }
        let chunk: Vec<u8> = self.data.drain(..size).collect();
        // The agent handles C strings, so NUL bytes would cut a message short.
        let text = String::from_utf8_lossy(&chunk).replace('\0', "\u{fffd}");
        (text, std::mem::take(&mut self.dropped))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn keeps_the_newest_output_and_counts_the_rest() {
        let mut ring = Ring::default();
        ring.push(&vec![b'a'; CAPACITY]);
        ring.push(b"end\n");
        let (first, dropped) = ring.take();
        assert_eq!((first.len(), dropped), (CHUNK, 4));
        let mut rest = String::new();
        while !ring.is_empty() {
            rest.push_str(&ring.take().0);
        }
        assert!(rest.ends_with("end\n"));
    }

    #[test]
    fn prefers_whole_lines() {
        let mut ring = Ring::default();
        ring.push(&[vec![b'a'; CHUNK - 10], vec![b'\n'], vec![b'b'; 100]].concat());
        assert!(ring.take().0.ends_with('\n'));
        assert_eq!(ring.take().0, "b".repeat(100));
    }

    #[test]
    fn replaces_bytes_the_agent_cannot_handle() {
        let mut ring = Ring::default();
        ring.push(b"a\0b\xff");
        assert_eq!(ring.take().0, "a\u{fffd}b\u{fffd}");
    }
}
