//! Decides whether an app that ended by itself is started again.

use std::time::Duration;

/// Attempts before the launcher gives up. The control plane then notices that the app is down, and builds it again. One more would wait 16 seconds, in which the control plane can already fail the app.
const MAX: u32 = 4;
/// An app that ran this long gets all attempts back.
const STABLE: Duration = Duration::from_secs(600);

/// Counts the restarts of one app.
#[derive(Default)]
pub struct Restarts {
    count: u32,
}

impl Restarts {
    /// Returns how long to wait before the next start of an app that ran for `uptime`, or None if it ended too often.
    pub fn next(&mut self, uptime: Duration) -> Option<Duration> {
        if uptime >= STABLE {
            self.count = 0;
        }
        if self.count == MAX {
            return None;
        }
        self.count += 1;
        Some(Duration::from_secs(1 << (self.count - 1)))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn waits_longer_each_time_and_gives_up() {
        let mut restarts = Restarts::default();
        let delays: Vec<_> = (0..6).map(|_| restarts.next(Duration::ZERO).map(|delay| delay.as_secs())).collect();
        assert_eq!(delays, [Some(1), Some(2), Some(4), Some(8), None, None]);
    }

    #[test]
    fn a_long_run_counts_as_a_recovery() {
        let mut restarts = Restarts::default();
        while restarts.next(STABLE / 2).is_some() {}
        assert_eq!(restarts.next(STABLE), Some(Duration::from_secs(1)));
    }
}
