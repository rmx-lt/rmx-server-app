import type { ReactNode } from "react";
import AppHeaderLogoBox from "@/components/app-header/AppHeaderLogoBox";
import BottomBar from "@/layouts/bottom-bar/BottomBar";

/** A page of one column, the same on a phone and on a PC. */
export default function PageWindow({ children }: { children: ReactNode }) {
    return (
        <div className="flex h-full w-full flex-col overflow-hidden bg-page text-fg">
            <header className="flex shrink-0 items-center gap-2.5 border-b border-line bg-surface px-4 py-2">
                <AppHeaderLogoBox />
                <span className="text-base font-semibold tracking-wide">RMX</span>
            </header>
            <main className="min-h-0 flex-1 overflow-y-auto">
                <div className="mx-auto w-full max-w-lg px-4 py-6 md:py-12">{children}</div>
            </main>
            <BottomBar />
        </div>
    );
}
