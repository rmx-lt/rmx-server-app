/** What the user can do when the server does not bring the mower. */
export default function ServerSteps() {
    return (
        <ul className="list-disc space-y-1 pl-4">
            <li>This device needs the internet.</li>
            <li>The mower must be on, at a place with a mobile network.</li>
        </ul>
    );
}
