// Docker bridge creation can notify Chromium of a host network change after
// navigation starts. Only replay safe document GETs, never clicks/mutations.
export async function navigate(page, url) {
  for (let attempt = 0; attempt < 3; attempt++) {
    try {
      return await page.goto(url);
    } catch (error) {
      const networkChanged = error.message.includes("net::ERR_NETWORK_CHANGED");
      const errorDocument = error.message.includes(
        'interrupted by another navigation to "chrome-error://chromewebdata/"',
      );
      if (attempt === 2 || (!networkChanged && !errorDocument)) throw error;
      // Finish the browser-generated error document before replaying a GET;
      // otherwise its pending commit can interrupt the new navigation too.
      await page.waitForURL("chrome-error://chromewebdata/", {
        waitUntil: "load",
        timeout: 5000,
      });
    }
  }
}
