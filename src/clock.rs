//! The clock leases are judged by (`lease`), so tests can move time instead of waiting.
//!
//! A lease reads time three ways, each with its own failure to guard against:
//!
//! 1. [`Clock::instant`]: how long ago *this process* refreshed its lease. Monotonic, so a
//!    jump of the wall clock cannot make a stale lease look fresh, and it counts the time the
//!    machine was asleep: the others' clocks went on, and stopped seeing the lease.
//! 2. [`Clock::unix_secs`]: the age of *another* holder's lease, against the store's
//!    LastModified, unless the lister's own lease shows this clock to be ahead of the store's
//!    (`lease::others`).
//! 3. [`Clock::sleep`]: the refresher's pause between rewrites.
//!
//! A [`Store`](crate::store::Store) carries its clock ([`Store::with_clock`]
//! (crate::store::Store::with_clock)); production uses [`SystemClock`]. The refinement
//! tests (`tests/refinement.rs`) advance their own one tick at a time, as the model does
//! (`verify/clock.qnt`).

use std::future::Future;
use std::pin::Pin;
use std::sync::Arc;
use std::time::Duration;

pub trait Clock: Send + Sync + 'static {
    /// A monotonic reading that includes suspends: only differences between two readings mean
    /// anything.
    fn instant(&self) -> Duration;
    /// The wall clock, in unix seconds.
    fn unix_secs(&self) -> i64;
    /// Resolves once `d` has passed on this clock.
    fn sleep(&self, d: Duration) -> Pin<Box<dyn Future<Output = ()> + Send>>;
}

/// The real time.
pub struct SystemClock;

impl Clock for SystemClock {
    fn instant(&self) -> Duration {
        since_boot()
    }

    fn unix_secs(&self) -> i64 {
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_secs() as i64)
            .unwrap_or(0)
    }

    fn sleep(&self, d: Duration) -> Pin<Box<dyn Future<Output = ()> + Send>> {
        Box::pin(tokio::time::sleep(d))
    }
}

/// `std::time::Instant` stops while the machine is suspended (Linux `CLOCK_MONOTONIC`, macOS
/// `CLOCK_UPTIME_RAW`), so a laptop that slept through its lease woke up believing it fresh.
#[cfg(any(target_os = "linux", target_os = "android", target_vendor = "apple"))]
fn since_boot() -> Duration {
    #[cfg(not(target_vendor = "apple"))]
    const CLOCK: libc::clockid_t = libc::CLOCK_BOOTTIME;
    // On Darwin this one runs on during sleep.
    #[cfg(target_vendor = "apple")]
    const CLOCK: libc::clockid_t = libc::CLOCK_MONOTONIC;
    let mut t = libc::timespec {
        tv_sec: 0,
        tv_nsec: 0,
    };
    // Safety: `t` is a valid timespec to write to.
    let r = unsafe { libc::clock_gettime(CLOCK, &mut t) };
    assert_eq!(r, 0, "reading the clock");
    Duration::new(t.tv_sec as u64, t.tv_nsec as u32)
}

#[cfg(not(any(target_os = "linux", target_os = "android", target_vendor = "apple")))]
fn since_boot() -> Duration {
    static START: std::sync::OnceLock<std::time::Instant> = std::sync::OnceLock::new();
    START.get_or_init(std::time::Instant::now).elapsed()
}

pub fn system() -> Arc<dyn Clock> {
    Arc::new(SystemClock)
}

#[cfg(all(test, target_os = "linux"))]
mod tests {
    use super::*;

    /// Leases are judged by time since boot, suspends included (as `/proc/uptime` counts).
    #[test]
    fn instant_counts_suspends() {
        let uptime = std::fs::read_to_string("/proc/uptime").unwrap();
        let up: f64 = uptime.split(' ').next().unwrap().parse().unwrap();
        let now = SystemClock.instant().as_secs_f64();
        assert!((now - up).abs() < 5.0, "{now} since boot, not {up}");
    }
}
