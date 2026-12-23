/** Between the tire centers (wiki Mower-Hardware). */
const WHEEL_DISTANCE_M = 0.375;

export interface Setpoint {
    /** Forward speed, m/s. */
    v: number;
    /** Turn rate, rad/s; positive turns left. */
    w: number;
}

/**
 * The setpoint for a joystick position (x right, y forward, each -1 to 1) at
 * a maximum speed. Fully to one side turns on the spot, with the wheels at the
 * maximum. When a wheel would be faster than that, speed and turn shrink
 * together, so the curve stays the same.
 */
export function steer(x: number, y: number, maxSpeed: number): Setpoint {
    const scale = maxSpeed / Math.max(1, Math.abs(x) + Math.abs(y));
    // `|| 0`: no -0 on the wire.
    return { v: y * scale || 0, w: (-2 * x * scale) / WHEEL_DISTANCE_M || 0 };
}

/** The speeds of the wheels for a setpoint. */
export function wheelSpeeds({ v, w }: Setpoint): { left: number; right: number } {
    const turn = (w * WHEEL_DISTANCE_M) / 2;
    return { left: v - turn, right: v + turn };
}
